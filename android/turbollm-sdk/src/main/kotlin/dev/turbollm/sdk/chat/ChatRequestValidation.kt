package dev.turbollm.sdk.chat

import dev.turbollm.core.CoreGenerationParams
import dev.turbollm.sdk.api.ChatCompletionRequest
import dev.turbollm.sdk.api.ChatMessage
import dev.turbollm.sdk.api.ChatRole
import dev.turbollm.sdk.api.ContentPart
import dev.turbollm.sdk.api.MessageContent
import dev.turbollm.sdk.api.TurboLLMException.InvalidRequest
import kotlinx.serialization.json.JsonElement
import kotlinx.serialization.json.JsonNull
import kotlinx.serialization.json.JsonObject
import kotlinx.serialization.json.JsonPrimitive
import kotlinx.serialization.json.booleanOrNull
import kotlinx.serialization.json.intOrNull

private const val MAX_STOP_SEQUENCES = 4
private const val ENABLE_THINKING = "enable_thinking"

/** A request that passed validation, in the terms the engine takes. */
internal data class ValidChatRequest(
    val messages: List<ChatMessage>,
    val params: CoreGenerationParams,
    val stops: List<String>,
)

/**
 * For an engine with no server of its own (LiteRT-LM): refuses what it cannot honour, by name, instead of ignoring it
 * (architecture §4.2): tool calling, structured output, `n > 1`, logprobs, llama-server's own fields and non-text
 * content. Out-of-range sampler values are invalid requests. A model that serves llama-server's API is sent the request
 * as it is, and llama-server checks it.
 */
internal fun ChatCompletionRequest.validated(): ValidChatRequest {
    firstUnsupportedParameter()?.let { field -> throw unsupportedParameter(field) }
    refuseToolMessages()
    refuseNonTextContent()
    checkRanges()
    return ValidChatRequest(messages, generationParams(), stop.orEmpty())
}

private fun ChatCompletionRequest.firstUnsupportedParameter(): String? = when {
    tools.isPresent() -> "tools"
    toolChoice.isPresent() -> "tool_choice"
    functions.isPresent() -> "functions"
    responseFormat.isPresent() && !responseFormat.isPlainTextFormat() -> "response_format"
    n.isPresent() && !n.isSingleChoice() -> "n"
    logprobs.isPresent() && !logprobs.isFalse() -> "logprobs"
    topLogprobs.isPresent() -> "top_logprobs"
    !extra.isNullOrEmpty() -> "extra"
    else -> null
}

private fun unsupportedParameter(field: String) = InvalidRequest(
    field,
    "The parameter '$field' is not supported by the loaded model's engine; a GGUF model on llama.cpp takes it.",
    InvalidRequest.Reason.UNSUPPORTED_PARAMETER,
)

private fun ChatCompletionRequest.refuseToolMessages() {
    messages.forEachIndexed { index, message ->
        val field = when {
            message.role == ChatRole.TOOL -> "role"
            message.toolCalls.isPresent() -> "tool_calls"
            message.toolCallId != null -> "tool_call_id"
            else -> return@forEachIndexed
        }
        throw InvalidRequest(
            "messages[$index].$field",
            "Tool messages are not supported by the loaded model's engine; a GGUF model on llama.cpp takes them.",
            InvalidRequest.Reason.UNSUPPORTED_PARAMETER,
        )
    }
}

private fun ChatCompletionRequest.refuseNonTextContent() {
    messages.forEachIndexed { index, message ->
        val unsupported = message.contentParts().filterIsInstance<ContentPart.Unsupported>().firstOrNull()
        if (unsupported != null) {
            throw InvalidRequest(
                "messages[$index].content",
                "Content parts of type '${unsupported.type}' are not supported by the loaded model's engine, only " +
                    "text; a GGUF model on llama.cpp loaded with its projector (--mmproj) takes them.",
                InvalidRequest.Reason.UNSUPPORTED_CONTENT,
            )
        }
    }
}

private fun ChatMessage.contentParts(): List<ContentPart> = (content as? MessageContent.Parts)?.parts.orEmpty()

private fun ChatCompletionRequest.checkRanges() {
    requireValid(messages.isNotEmpty(), "messages", "messages must not be empty.")
    requireValid(temperature == null || temperature in 0f..2f, "temperature", "temperature must be between 0 and 2.")
    requireValid(topP == null || topP in 0f..1f, "top_p", "top_p must be between 0 and 1.")
    requireValid(topK == null || topK >= 0, "top_k", "top_k must be 0 or more.")
    requireValid(maxTokens == null || maxTokens >= 1, "max_tokens", "max_tokens must be 1 or more.")
    requireValid(
        maxCompletionTokens == null || maxCompletionTokens >= 1,
        "max_completion_tokens",
        "max_completion_tokens must be 1 or more.",
    )
    requireValid(stop.orEmpty().size <= MAX_STOP_SEQUENCES, "stop", "stop takes at most $MAX_STOP_SEQUENCES sequences.")
}

private fun requireValid(valid: Boolean, param: String, message: String) {
    if (!valid) throw InvalidRequest(param, message)
}

/** ADR-447 point 7: when both token limits are set, the smaller wins. */
private fun ChatCompletionRequest.generationParams() = CoreGenerationParams(
    maxTokens = listOfNotNull(maxTokens, maxCompletionTokens).minOrNull(),
    temperature = temperature,
    topP = topP,
    topK = topK,
    seed = seed,
    enableThinking = !turnsThinkingOff(),
    templateKwargs = templateKwargsForTheEngine(),
)

/** A positive `thinking_budget_tokens` is not enforced in M1 (recorded debt); only 0 turns thinking off. */
private fun ChatCompletionRequest.turnsThinkingOff(): Boolean =
    thinkingBudgetTokens == 0 || (chatTemplateKwargs?.get(ENABLE_THINKING) as? JsonPrimitive)?.booleanOrNull == false

private fun ChatCompletionRequest.templateKwargsForTheEngine(): Map<String, String> =
    chatTemplateKwargs.orEmpty()
        .filterKeys { it != ENABLE_THINKING }
        .mapValues { (_, value) -> value.toString() }

private fun JsonElement?.isPresent(): Boolean = this != null && this !is JsonNull

private fun JsonElement?.isPlainTextFormat(): Boolean =
    ((this as? JsonObject)?.get("type") as? JsonPrimitive)?.let { it.isString && it.content == "text" } == true

private fun JsonElement?.isSingleChoice(): Boolean = (this as? JsonPrimitive)?.intOrNull == 1

private fun JsonElement?.isFalse(): Boolean = (this as? JsonPrimitive)?.booleanOrNull == false
