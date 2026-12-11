package dev.turbollm.sdk.chat

import dev.turbollm.sdk.api.ChatCompletion
import dev.turbollm.sdk.api.ChatCompletionChunk
import dev.turbollm.sdk.api.ChatCompletionRequest
import dev.turbollm.sdk.api.TurboLLMException
import dev.turbollm.sdk.bridge.EngineGateway
import dev.turbollm.sdk.bridge.ServeCall
import dev.turbollm.sdk.bridge.ServedReply
import dev.turbollm.sdk.internal.sdkJson
import java.io.ByteArrayOutputStream
import kotlinx.coroutines.flow.Flow
import kotlinx.coroutines.flow.flow
import kotlinx.serialization.SerializationException
import kotlinx.serialization.json.JsonArray
import kotlinx.serialization.json.JsonElement
import kotlinx.serialization.json.JsonNull
import kotlinx.serialization.json.JsonObject
import kotlinx.serialization.json.JsonPrimitive
import kotlinx.serialization.json.contentOrNull
import kotlinx.serialization.json.doubleOrNull
import kotlinx.serialization.json.jsonObject
import kotlinx.serialization.json.longOrNull

private const val CHAT_PATH = "/v1/chat/completions"
private const val POST = "POST"
private const val DONE = "[DONE]"
private const val MILLIS_PER_SECOND = 1_000.0
private val JSON_HEADERS = listOf("Content-Type" to "application/json")

/**
 * The typed chat API on a model that serves llama-server's API: the request goes to llama-server's
 * `/v1/chat/completions` as JSON, as an HTTP client would send it ([ChatCompletionRequest.extra] merged in), and its
 * reply is read back into the SDK's types. llama-server checks the request; nothing is refused here.
 */
internal class ServedChat(private val engines: EngineGateway) {

    suspend fun complete(request: ChatCompletionRequest): ChatCompletion = engines.serve(call(request, false)).use {
        val reply = it.wholeBody()
        if (it.status !in 200..299) throw failureOf(it.status, reply)
        decode(reply) { element -> sdkJson.decodeFromJsonElement(ChatCompletion.serializer(), element.withTextContent()) }
    }

    fun stream(request: ChatCompletionRequest): Flow<ChatCompletionChunk> = flow {
        engines.serve(call(request, true)).use { reply ->
            if (reply.status !in 200..299) throw failureOf(reply.status, reply.wholeBody())
            val events = SseEvents()
            while (true) {
                val chunk = reply.nextChunk() ?: break
                for (data in events.feed(chunk)) {
                    if (data == DONE) return@use
                    emit(chunkOf(data))
                }
            }
        }
    }

    private fun call(request: ChatCompletionRequest, stream: Boolean): ServeCall {
        val fields = sdkJson.encodeToJsonElement(ChatCompletionRequest.serializer(), request).jsonObject - "extra"
        val body = JsonObject(fields + request.extra.orEmpty() + ("stream" to JsonPrimitive(stream)))
        return ServeCall(
            method = POST,
            path = CHAT_PATH,
            headers = JSON_HEADERS,
            body = sdkJson.encodeToString(JsonElement.serializer(), body).encodeToByteArray(),
        )
    }
}

private suspend fun ServedReply.wholeBody(): ByteArray {
    if (!isStream) return body
    val all = ByteArrayOutputStream()
    while (true) all.write(nextChunk() ?: break)
    return all.toByteArray()
}

private fun chunkOf(data: String): ChatCompletionChunk = decode(data.encodeToByteArray()) { element ->
    (element as? JsonObject)?.get("error")?.let { throw failureOf(errorStatusOf(it), element) }
    sdkJson.decodeFromJsonElement(ChatCompletionChunk.serializer(), element.withProgressSpeed())
}

private fun <T> decode(bytes: ByteArray, read: (JsonElement) -> T): T = try {
    read(sdkJson.parseToJsonElement(bytes.decodeToString()))
} catch (unreadable: SerializationException) {
    throw TurboLLMException.EngineFailure("llama-server sent a reply the SDK cannot read: ${unreadable.message}")
} catch (unreadable: IllegalArgumentException) {
    throw TurboLLMException.EngineFailure("llama-server sent a reply the SDK cannot read: ${unreadable.message}")
}

/** llama-server leaves a reply that is only tool calls without content (`null`); the SDK's message always has text. */
private fun JsonElement.withTextContent(): JsonElement {
    val reply = this as? JsonObject ?: return this
    val choices = reply["choices"] as? JsonArray ?: return this
    val fixed = choices.map { choice ->
        val choiceObject = choice as? JsonObject ?: return@map choice
        val message = choiceObject["message"] as? JsonObject ?: return@map choice
        if (message["content"].let { it == null || it is JsonNull }) {
            JsonObject(choiceObject + ("message" to JsonObject(message + ("content" to JsonPrimitive("")))))
        } else {
            choice
        }
    }
    return JsonObject(reply + ("choices" to JsonArray(fixed)))
}

/** llama-server's `prompt_progress` has no speed; the SDK's has [dev.turbollm.sdk.api.PromptProgress.tps]. */
private fun JsonElement.withProgressSpeed(): JsonElement {
    val chunk = this as? JsonObject ?: return this
    val progress = chunk["prompt_progress"] as? JsonObject ?: return this
    if (progress.containsKey("tps")) return this
    val processed = (progress["processed"] as? JsonPrimitive)?.longOrNull ?: 0
    val cache = (progress["cache"] as? JsonPrimitive)?.longOrNull ?: 0
    val ms = (progress["time_ms"] as? JsonPrimitive)?.doubleOrNull ?: 0.0
    val tps = if (ms > 0) (processed - cache) * MILLIS_PER_SECOND / ms else 0.0
    return JsonObject(chunk + ("prompt_progress" to JsonObject(progress + ("tps" to JsonPrimitive(tps)))))
}

private fun failureOf(status: Int, body: ByteArray): TurboLLMException {
    val element = runCatching { sdkJson.parseToJsonElement(body.decodeToString()) }.getOrNull()
    return failureOf(status, element ?: JsonPrimitive(body.decodeToString()))
}

/**
 * llama-server's error, `{"error":{"code","message","type"}}`, as the SDK's exception: a prompt too long for the
 * context, a refused request, or an engine failure.
 */
private fun failureOf(status: Int, element: JsonElement): TurboLLMException {
    val error = ((element as? JsonObject)?.get("error") as? JsonObject)
    val message = (error?.get("message") as? JsonPrimitive)?.contentOrNull
        ?: (element as? JsonPrimitive)?.contentOrNull
        ?: "llama-server answered $status."
    return when ((error?.get("type") as? JsonPrimitive)?.contentOrNull) {
        "exceed_context_size_error" -> TurboLLMException.ContextLengthExceeded(message)
        "invalid_request_error", "not_found_error" -> TurboLLMException.InvalidRequest(null, message)
        "not_supported_error" ->
            TurboLLMException.InvalidRequest(null, message, TurboLLMException.InvalidRequest.Reason.UNSUPPORTED_PARAMETER)
        else -> if (status == 400) TurboLLMException.InvalidRequest(null, message) else TurboLLMException.EngineFailure(message)
    }
}

private fun errorStatusOf(error: JsonElement): Int =
    ((error as? JsonObject)?.get("code") as? JsonPrimitive)?.contentOrNull?.toIntOrNull() ?: 500

/**
 * Server-sent events from chunks cut anywhere: whole events only, each event's `data:` lines joined; comments and
 * other fields skipped. Bytes are kept until an event ends, so a character split across chunks decodes whole.
 */
internal class SseEvents {
    private val pending = ByteArrayOutputStream()

    fun feed(chunk: ByteArray): List<String> {
        pending.write(chunk)
        val bytes = pending.toByteArray()
        val events = mutableListOf<String>()
        var start = 0
        while (true) {
            val end = eventEnd(bytes, start) ?: break
            dataOf(bytes.decodeToString(start, end.first))?.let(events::add)
            start = end.second
        }
        pending.reset()
        pending.write(bytes, start, bytes.size - start)
        return events
    }

    /** Where the event starting at [from] ends, and where the next begins. */
    private fun eventEnd(bytes: ByteArray, from: Int): Pair<Int, Int>? {
        var i = from
        while (i < bytes.size - 1) {
            if (bytes[i] == '\n'.code.toByte() && bytes[i + 1] == '\n'.code.toByte()) return i to i + 2
            if (i < bytes.size - 3 && bytes[i] == '\r'.code.toByte() && bytes[i + 1] == '\n'.code.toByte() &&
                bytes[i + 2] == '\r'.code.toByte() && bytes[i + 3] == '\n'.code.toByte()
            ) {
                return i to i + 4
            }
            i++
        }
        return null
    }

    private fun dataOf(event: String): String? {
        val data = event.lineSequence()
            .map { it.removeSuffix("\r") }
            .filter { it.startsWith("data:") }
            .map { it.removePrefix("data:").removePrefix(" ") }
            .toList()
        return if (data.isEmpty()) null else data.joinToString("\n")
    }
}
