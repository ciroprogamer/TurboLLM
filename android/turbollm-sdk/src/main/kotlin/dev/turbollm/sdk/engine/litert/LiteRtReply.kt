package dev.turbollm.sdk.engine.litert

import dev.turbollm.core.CoreEngineEvent
import dev.turbollm.core.CoreFinishReason
import dev.turbollm.sdk.api.TurboLLMException
import dev.turbollm.sdk.internal.Clock
import kotlinx.coroutines.CancellationException
import kotlinx.coroutines.currentCoroutineContext
import kotlinx.coroutines.flow.Flow
import kotlinx.coroutines.flow.FlowCollector
import kotlinx.coroutines.flow.flow
import kotlinx.coroutines.isActive

/**
 * One reply in its own conversation, on the engine thread (architecture §2.7). A chunk's thinking becomes
 * [CoreEngineEvent.Reasoning] and its answer text [CoreEngineEvent.Text]. Timings are wall-clock, and the conversation
 * is always closed: after a cancel, first stopping the process.
 *
 * Usage: a conversation takes in its context (system prompt, history) and the user turn only once the reply starts, so
 * what it holds before the send leaves them out (nothing, for a fresh one). Counted from there, the whole prompt went
 * among the generated tokens: 942 for a reply of about 40 to "Hi". The prompt, its time and the generated tokens are
 * LiteRT's own benchmark's when it counted the prompt, as the core's LiteRT engine reads them; a chunk can carry more
 * than one token, so the pieces streamed (thinking included) stand for the generated tokens only without one. Then the
 * prompt is what the conversation holds at the end less the pieces (short by the thinking, where LiteRT keeps that out
 * of the cache), timed to the first chunk. The generation is timed from the first chunk to the end.
 */
private const val MILLIS_PER_SECOND = 1000.0

internal class LiteRtReply(private val model: LiteRtModel, private val clock: Clock) {

    fun events(prompt: LiteRtPrompt): Flow<CoreEngineEvent> = flow {
        val conversation = model.newConversation(prompt)
        var answered = false
        try {
            emit(stream(conversation, prompt))
            answered = true
        } catch (failure: Exception) {
            throw asReplyFailure(failure)
        } finally {
            if (answered) conversation.close() else abandon(conversation)
        }
    }

    private suspend fun FlowCollector<CoreEngineEvent>.stream(
        conversation: LiteRtConversation,
        prompt: LiteRtPrompt,
    ): CoreEngineEvent.Done {
        val heldBeforeSend = conversation.tokenCount()
        val sent = clock.nowMillis()
        var firstChunkAt: Long? = null
        var pieces = 0
        conversation.reply(prompt.userTurn).collect { chunk ->
            if (firstChunkAt == null) firstChunkAt = reportPrefill(heldBeforeSend, sent)
            if (chunk.thought.isNotEmpty() || chunk.text.isNotEmpty()) pieces++
            emitParts(chunk)
        }
        val ended = clock.nowMillis()
        val prefilled = firstChunkAt ?: ended
        val measured = conversation.benchmark()?.takeIf { it.prefillTokens > 0 && it.prefillTokensPerSecond > 0 }
        val completionTokens = measured?.decodeTokens?.takeIf { it > 0 } ?: pieces
        return CoreEngineEvent.Done(
            reason = finishReason(completionTokens, prompt.maxOutputTokens),
            promptTokens = measured?.prefillTokens ?: maxOf(conversation.tokenCount() - pieces, heldBeforeSend),
            completionTokens = completionTokens,
            promptMs = measured?.let { it.prefillTokens * MILLIS_PER_SECOND / it.prefillTokensPerSecond }
                ?: (prefilled - sent).toDouble(),
            genMs = (ended - prefilled).toDouble(),
        )
    }

    /** LiteRT does not say when its prefill ends; the first chunk arriving is the earliest sign of it. */
    private suspend fun FlowCollector<CoreEngineEvent>.reportPrefill(promptTokens: Int, sent: Long): Long {
        val firstChunkAt = clock.nowMillis()
        emit(CoreEngineEvent.Prefilled(promptTokens, (firstChunkAt - sent).toDouble()))
        return firstChunkAt
    }

    /** Thinking first, as the model produced it before the answer; empty parts are not emitted. */
    private suspend fun FlowCollector<CoreEngineEvent>.emitParts(chunk: LiteRtChunk) {
        if (chunk.thought.isNotEmpty()) emit(CoreEngineEvent.Reasoning(chunk.thought))
        if (chunk.text.isNotEmpty()) emit(CoreEngineEvent.Text(chunk.text))
    }

    /** LiteRT says nothing about why a reply ended; one that used its whole budget was cut short. */
    private fun finishReason(completionTokens: Int, maxOutputTokens: Int?): CoreFinishReason =
        if (maxOutputTokens != null && completionTokens >= maxOutputTokens) {
            CoreFinishReason.LENGTH
        } else {
            CoreFinishReason.STOP
        }

    /** Once the collector has cancelled, whatever LiteRT throws is that cancel showing up, not a failure. */
    private suspend fun asReplyFailure(failure: Exception): Exception = when {
        !currentCoroutineContext().isActive -> CancellationException("The reply was cancelled.").apply {
            initCause(failure)
        }
        failure is TurboLLMException || failure is CancellationException -> failure
        else -> TurboLLMException.EngineFailure("LiteRT-LM failed while generating: ${failure.message}", failure)
    }

    /**
     * Stops and closes a conversation whose reply did not finish. A failure here would only hide the reason
     * the reply ended (a cancel, or the error already being thrown), so it is deliberately not reported.
     */
    private fun abandon(conversation: LiteRtConversation) {
        runCatching { conversation.cancel() }
        runCatching { conversation.close() }
    }
}
