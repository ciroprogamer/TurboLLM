package dev.turbollm.sdk.chat

import dev.turbollm.core.CoreEngineEvent
import dev.turbollm.sdk.FinishReason
import dev.turbollm.sdk.api.ChatChoice
import dev.turbollm.sdk.api.ChatCompletion
import dev.turbollm.sdk.api.ChatCompletionChunk
import dev.turbollm.sdk.api.ChatCompletionMessage
import dev.turbollm.sdk.api.ChatCompletionRequest
import dev.turbollm.sdk.api.Timings
import dev.turbollm.sdk.api.TurboLLMException
import dev.turbollm.sdk.api.Usage
import dev.turbollm.sdk.bridge.EngineGateway
import dev.turbollm.sdk.bridge.GenerationEvent
import dev.turbollm.sdk.bridge.toPublic
import dev.turbollm.sdk.internal.Clock
import dev.turbollm.sdk.internal.chatCompletionId
import dev.turbollm.sdk.internal.monotonicClock
import kotlinx.coroutines.CancellationException
import kotlinx.coroutines.flow.Flow
import kotlinx.coroutines.flow.FlowCollector
import kotlinx.coroutines.flow.catch
import kotlinx.coroutines.flow.emitAll
import kotlinx.coroutines.flow.flow
import kotlinx.coroutines.flow.transformWhile

private const val MILLIS_PER_SECOND = 1_000.0

/**
 * Runs OpenAI chat requests on the loaded engine (architecture §1.3 flow A): validate, resolve the model, wait
 * at the core's generation gate, generate, cut the content at the first stop sequence, and report usage. Cancelling
 * the collector cancels the engine's generation and releases the gate.
 */
internal class ChatService(
    private val resolver: ModelResolver,
    private val engines: EngineGateway,
    private val clock: Clock = monotonicClock,
    private val epochSeconds: () -> Long = { System.currentTimeMillis() / 1_000 },
) {
    private val served = ServedChat(engines)

    fun stream(request: ChatCompletionRequest): Flow<ChatCompletionChunk> = flow {
        if (servesItself(request)) return@flow emitAll(served.stream(request))
        val includeUsage = request.streamOptions?.includeUsage == true
        val returnProgress = request.returnProgress == true
        val assembler = ChunkAssembler(chatCompletionId(), epochSeconds(), request.model, includeUsage, returnProgress)
        reply(request).collect { part -> assembler.chunksFor(part).forEach { emit(it) } }
    }

    suspend fun complete(request: ChatCompletionRequest): ChatCompletion {
        if (servesItself(request)) return served.complete(request)
        val collected = CollectedReply()
        reply(request).collect(collected::add)
        return collected.toCompletion(chatCompletionId(), epochSeconds(), request.model)
    }

    /** [ModelResolver.autoLoadOnRequest]: a request naming an installed model that is not loaded loads it first. */
    val loadsOnRequest: Boolean get() = resolver.autoLoadOnRequest

    /** The loaded model [model] names, loading it when [loadsOnRequest]; else ModelNotLoaded or ModelNotFound. */
    suspend fun load(model: String) = resolver.resolve(model)

    suspend fun isLoaded(model: String): Boolean = resolver.loadedModelNamed(model) != null

    /**
     * True when the model the request names answers llama-server's API, so llama-server takes the request as it is.
     * A request the engine path would refuse may first load its model ([loadsOnRequest]): llama-server takes what that
     * path refuses (tools, images, llama-server's own fields).
     */
    private suspend fun servesItself(request: ChatCompletionRequest): Boolean {
        resolver.loadedModelNamed(request.model)?.let { return it.llamaServer }
        if (!resolver.autoLoadOnRequest) return false
        try {
            request.validated()
            return false
        } catch (_: TurboLLMException.InvalidRequest) {
            return resolver.resolve(request.model).llamaServer
        }
    }

    private fun reply(request: ChatCompletionRequest): Flow<ReplyPart> = flow {
        val valid = request.validated()
        resolver.resolve(request.model)
        emitAll(engines.generate(valid.messages, valid.params).toReplyParts(valid.stops, clock))
    }
}

/** One reply as the chat layer sees it: content already cut at a stop, and one [End] with its usage. */
internal sealed interface ReplyPart {
    data object Started : ReplyPart

    /** How far the prefill has come, from an engine that can tell ([CoreEngineEvent.PrefillProgress]). */
    data class PrefillProgress(val processed: Int, val cached: Int, val total: Int, val elapsedMs: Double) : ReplyPart
    data class Content(val text: String) : ReplyPart
    data class Reasoning(val text: String) : ReplyPart
    data class End(val reason: FinishReason, val usage: Usage, val timings: Timings?) : ReplyPart
}

/**
 * Stops apply to content only, never to reasoning (llama-server behaviour). A matched stop ends the flow early,
 * which cancels the engine's generation; after `Done` the engine is left to finish on its own, so a completed
 * generation is never aborted. Engine errors other than the SDK's own and cancellation become
 * [TurboLLMException.EngineFailure].
 */
private fun Flow<GenerationEvent>.toReplyParts(stops: List<String>, clock: Clock): Flow<ReplyPart> {
    val reply = StoppableReply(StopMatcher(stops), clock)
    return transformWhile { event -> reply.continueAfter(event, this) }
        .catch { failure -> throw failure.asEngineFailure() }
}

private class StoppableReply(private val matcher: StopMatcher, private val clock: Clock) {
    private var prefilled = CoreEngineEvent.Prefilled(promptTokens = 0, promptMs = 0.0)
    private var drafted: CoreEngineEvent.Drafted? = null
    private var generatedPieces = 0
    private var firstPieceAt = 0L

    suspend fun continueAfter(event: GenerationEvent, out: FlowCollector<ReplyPart>): Boolean = when (event) {
        GenerationEvent.Started -> {
            out.emit(ReplyPart.Started)
            true
        }
        is GenerationEvent.Engine -> continueAfter(event.event, out)
    }

    private suspend fun continueAfter(event: CoreEngineEvent, out: FlowCollector<ReplyPart>): Boolean = when (event) {
        is CoreEngineEvent.PrefillProgress -> {
            out.emit(ReplyPart.PrefillProgress(event.processed, event.cached, event.total, event.elapsedMs))
            true
        }
        is CoreEngineEvent.Prefilled -> {
            prefilled = event
            true
        }
        is CoreEngineEvent.Reasoning -> {
            countPiece()
            out.emit(ReplyPart.Reasoning(event.text))
            true
        }
        is CoreEngineEvent.Text -> {
            countPiece()
            continueAfterContent(event.text, out)
        }
        is CoreEngineEvent.Drafted -> {
            drafted = event
            true
        }
        is CoreEngineEvent.Done -> {
            out.emitContent(matcher.flush())
            out.emit(event.toEnd(drafted))
            true
        }
    }

    private suspend fun continueAfterContent(text: String, out: FlowCollector<ReplyPart>): Boolean {
        val outcome = matcher.feed(text)
        out.emitContent(outcome.text)
        if (outcome.matched) out.emit(endAtStop())
        return !outcome.matched
    }

    private fun countPiece() {
        if (generatedPieces == 0) firstPieceAt = clock.nowMillis()
        generatedPieces++
    }

    /**
     * The engine is cancelled before it reports its own counts. The prompt comes from its [CoreEngineEvent.Prefilled]
     * report; the pieces seen so far, and the time since the first, stand in for the generated tokens.
     */
    private fun endAtStop(): ReplyPart.End {
        val promptTokens = prefilled.promptTokens
        val genMs = (clock.nowMillis() - firstPieceAt).toDouble()
        return ReplyPart.End(
            reason = FinishReason.STOP,
            usage = Usage(promptTokens, generatedPieces, promptTokens + generatedPieces),
            timings = timingsOf(promptTokens, prefilled.promptMs, generatedPieces, genMs),
        )
    }

    private suspend fun FlowCollector<ReplyPart>.emitContent(text: String) {
        if (text.isNotEmpty()) emit(ReplyPart.Content(text))
    }
}

private fun CoreEngineEvent.Done.toEnd(drafted: CoreEngineEvent.Drafted?) = ReplyPart.End(
    reason = reason.toPublic(),
    usage = Usage(promptTokens, completionTokens, promptTokens + completionTokens),
    timings = timingsOf(promptTokens, promptMs, completionTokens, genMs)
        .copy(draftN = drafted?.proposed, draftNAccepted = drafted?.accepted),
)

private fun timingsOf(promptTokens: Int, promptMs: Double, generated: Int, genMs: Double) = Timings(
    promptN = promptTokens,
    promptMs = promptMs,
    promptPerSecond = tokensPerSecond(promptTokens, promptMs),
    predictedN = generated,
    predictedMs = genMs,
    predictedPerSecond = tokensPerSecond(generated, genMs),
)

private fun tokensPerSecond(tokens: Int, ms: Double): Double =
    if (ms > 0) tokens * MILLIS_PER_SECOND / ms else 0.0

private fun Throwable.asEngineFailure(): Throwable = when (this) {
    is CancellationException, is TurboLLMException -> this
    else -> TurboLLMException.EngineFailure(message ?: "The engine failed while generating.", this)
}

private class CollectedReply {
    private val content = StringBuilder()
    private val reasoning = StringBuilder()
    private var end: ReplyPart.End? = null

    fun add(part: ReplyPart) {
        when (part) {
            ReplyPart.Started, is ReplyPart.PrefillProgress -> Unit
            is ReplyPart.Content -> content.append(part.text)
            is ReplyPart.Reasoning -> reasoning.append(part.text)
            is ReplyPart.End -> end = part
        }
    }

    fun toCompletion(id: String, created: Long, model: String): ChatCompletion {
        val finished = end ?: throw TurboLLMException.EngineFailure("The engine ended the reply without finishing it.")
        val message = ChatCompletionMessage(content.toString(), reasoning.toString().ifEmpty { null })
        return ChatCompletion(
            id = id,
            created = created,
            model = model,
            choices = listOf(ChatChoice(index = 0, message = message, finishReason = finished.reason)),
            usage = finished.usage,
            timings = finished.timings,
        )
    }
}
