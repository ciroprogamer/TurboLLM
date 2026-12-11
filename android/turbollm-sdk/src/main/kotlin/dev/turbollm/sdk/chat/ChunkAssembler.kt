package dev.turbollm.sdk.chat

import dev.turbollm.sdk.FinishReason
import dev.turbollm.sdk.api.ChatCompletionChunk
import dev.turbollm.sdk.api.ChatRole
import dev.turbollm.sdk.api.ChunkChoice
import dev.turbollm.sdk.api.ChunkDelta
import dev.turbollm.sdk.api.PromptProgress

private const val MILLIS_PER_SECOND = 1_000.0

/**
 * Turns one reply into OpenAI stream chunks, in order: the role, (when the client asked for progress) the prefill's
 * progress as llama-server reports it, each an empty delta carrying `prompt_progress`, the content and reasoning
 * deltas, a final chunk with `finish_reason` and timings, then (when the client asked for usage) a chunk with no
 * choices and the usage.
 */
internal class ChunkAssembler(
    private val id: String,
    private val created: Long,
    private val model: String,
    private val includeUsage: Boolean,
    private val returnProgress: Boolean,
) {
    fun chunksFor(part: ReplyPart): List<ChatCompletionChunk> = when (part) {
        ReplyPart.Started -> listOf(choiceChunk(ChunkDelta(role = ChatRole.ASSISTANT)))
        is ReplyPart.PrefillProgress -> if (returnProgress) listOf(progressChunk(part)) else emptyList()
        is ReplyPart.Content -> listOf(choiceChunk(ChunkDelta(content = part.text)))
        is ReplyPart.Reasoning -> listOf(choiceChunk(ChunkDelta(reasoningContent = part.text)))
        is ReplyPart.End -> closingChunks(part)
    }

    private fun closingChunks(end: ReplyPart.End): List<ChatCompletionChunk> {
        val finish = choiceChunk(ChunkDelta(), end.reason).copy(timings = end.timings)
        return if (includeUsage) listOf(finish, usageChunk(end)) else listOf(finish)
    }

    private fun progressChunk(progress: ReplyPart.PrefillProgress): ChatCompletionChunk {
        val decoded = progress.processed - progress.cached
        val promptProgress = PromptProgress(
            total = progress.total,
            cache = progress.cached,
            processed = progress.processed,
            timeMs = progress.elapsedMs.toLong(),
            tps = if (progress.elapsedMs > 0) decoded * MILLIS_PER_SECOND / progress.elapsedMs else 0.0,
        )
        return choiceChunk(ChunkDelta()).copy(promptProgress = promptProgress)
    }

    private fun choiceChunk(delta: ChunkDelta, finishReason: FinishReason? = null) =
        chunk(choices = listOf(ChunkChoice(index = 0, delta = delta, finishReason = finishReason)))

    private fun usageChunk(end: ReplyPart.End) = chunk(choices = emptyList()).copy(usage = end.usage)

    private fun chunk(choices: List<ChunkChoice>) =
        ChatCompletionChunk(id = id, created = created, model = model, choices = choices)
}
