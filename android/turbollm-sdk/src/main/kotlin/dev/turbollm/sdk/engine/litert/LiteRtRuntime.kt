package dev.turbollm.sdk.engine.litert

import kotlinx.coroutines.flow.Flow

/**
 * LiteRT-LM as [LiteRtLmEngine] sees it. [AarLiteRtRuntime] is the production one, over Google's AAR;
 * JVM tests pass a scripted fake. Every call is blocking and is made on the engine's own thread.
 */
internal fun interface LiteRtRuntime {
    /** Initialises the model; throws `TurboLLMException.EngineUnavailable` when LiteRT cannot run here at all. */
    fun open(config: LiteRtModelConfig): LiteRtModel
}

internal data class LiteRtModelConfig(
    val path: String,
    val backend: LiteRtBackend,
    val maxTokens: Int,
    val cacheDir: String,
)

internal sealed interface LiteRtBackend {
    data object Gpu : LiteRtBackend
    data class Cpu(val threads: Int) : LiteRtBackend
}

internal interface LiteRtModel : AutoCloseable {
    fun newConversation(prompt: LiteRtPrompt): LiteRtConversation
}

internal interface LiteRtConversation : AutoCloseable {
    /** The reply to [userTurn], as the chunks LiteRT streams (each one new output, not the reply so far). */
    fun reply(userTurn: String): Flow<LiteRtChunk>

    /** Tokens in the conversation's KV cache, prefill and decode together. */
    fun tokenCount(): Int

    /** LiteRT's own account of the last reply, read once it ended; null when it has none. */
    fun benchmark(): LiteRtBenchmark?

    /** Stops an in-flight reply; what the reply's flow does next is undocumented. */
    fun cancel()
}

/**
 * LiteRT's own count and speed for a reply's prefill: one step for the system prompt, the history and the user turn
 * together (on the desktop library, 70 tokens for all three of a two-turn chat); and its count of the tokens it then
 * generated, thinking included (0 when it does not say).
 */
internal data class LiteRtBenchmark(
    val prefillTokens: Int,
    val prefillTokensPerSecond: Double,
    val decodeTokens: Int = 0,
)

/**
 * One streamed piece of a reply: [text] is answer text, [thought] is the model's thinking (LiteRT-LM's
 * `thought` channel). Either may be empty.
 */
internal data class LiteRtChunk(val text: String = "", val thought: String = "")
