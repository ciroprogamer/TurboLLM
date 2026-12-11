package dev.turbollm.sdk.api

import kotlinx.serialization.SerialName
import kotlinx.serialization.Serializable
import kotlinx.serialization.json.JsonElement
import kotlinx.serialization.json.JsonObject

/**
 * An OpenAI chat completion request. A model that serves llama-server's API ([dev.turbollm.sdk.LoadedModel.llamaServer])
 * takes all of it, as llama-server does, and [extra] adds any other llama-server field (`min_p`, `grammar`,
 * `repeat_penalty`, ...). On every other engine the fields from `tools` on are refused by name, never ignored.
 */
@Serializable
data class ChatCompletionRequest(
    val model: String,
    val messages: List<ChatMessage>,
    val stream: Boolean = false,
    @SerialName("stream_options") val streamOptions: StreamOptions? = null,
    val temperature: Float? = null,
    @SerialName("top_p") val topP: Float? = null,
    @SerialName("top_k") val topK: Int? = null,
    @SerialName("max_tokens") val maxTokens: Int? = null,
    @SerialName("max_completion_tokens") val maxCompletionTokens: Int? = null,
    @Serializable(with = StopSequencesSerializer::class) val stop: List<String>? = null,
    val seed: Long? = null,
    @SerialName("chat_template_kwargs") val chatTemplateKwargs: JsonObject? = null,
    @SerialName("thinking_budget_tokens") val thinkingBudgetTokens: Int? = null,
    val tools: JsonElement? = null,
    @SerialName("tool_choice") val toolChoice: JsonElement? = null,
    val functions: JsonElement? = null,
    @SerialName("response_format") val responseFormat: JsonElement? = null,
    val n: JsonElement? = null,
    val logprobs: JsonElement? = null,
    @SerialName("top_logprobs") val topLogprobs: JsonElement? = null,
    /** llama-server's `return_progress`: a stream also reports the prefill's [PromptProgress], where the engine can. */
    @SerialName("return_progress") val returnProgress: Boolean? = null,
    /** More llama-server request fields, sent as they are; a field above with the same name is replaced. */
    val extra: JsonObject? = null,
)
