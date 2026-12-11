package dev.turbollm.sdk.api

import dev.turbollm.sdk.FinishReason
import kotlinx.serialization.SerialName
import kotlinx.serialization.Serializable
import kotlinx.serialization.json.JsonElement

@Serializable
data class ChatCompletionChunk(
    val id: String,
    @SerialName("object") val objectType: String = "chat.completion.chunk",
    val created: Long,
    val model: String,
    val choices: List<ChunkChoice>,
    val usage: Usage? = null,
    val timings: Timings? = null,
    @SerialName("prompt_progress") val promptProgress: PromptProgress? = null,
)

/**
 * How far the prompt's prefill has come, as llama-server reports it to a request with `return_progress`: prompt
 * tokens in the KV cache so far ([processed], the reused prefix included), the reused prefix ([cache]), the prompt's
 * size, and the milliseconds since the prefill began. [tps] is TurboLLM's own: the new tokens per second so far.
 */
@Serializable
data class PromptProgress(
    val total: Int,
    val cache: Int,
    val processed: Int,
    @SerialName("time_ms") val timeMs: Long,
    val tps: Double,
)

@Serializable
data class ChunkChoice(
    val index: Int,
    val delta: ChunkDelta,
    @SerialName("finish_reason") val finishReason: FinishReason? = null,
)

@Serializable
data class ChunkDelta(
    val role: ChatRole? = null,
    val content: String? = null,
    @SerialName("reasoning_content") val reasoningContent: String? = null,
    /** Tool calls as they stream, from a model that serves llama-server's API and was given `tools`. */
    @SerialName("tool_calls") val toolCalls: JsonElement? = null,
)
