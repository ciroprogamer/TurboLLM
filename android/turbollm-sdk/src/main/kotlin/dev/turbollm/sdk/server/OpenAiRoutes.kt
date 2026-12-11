package dev.turbollm.sdk.server

import dev.turbollm.sdk.api.ChatCompletion
import dev.turbollm.sdk.api.ChatCompletionRequest
import dev.turbollm.sdk.api.ModelList
import dev.turbollm.sdk.api.TurboLLMException
import dev.turbollm.sdk.chat.ChatService
import dev.turbollm.sdk.internal.sdkJson
import io.ktor.http.ContentType
import io.ktor.http.HttpHeaders
import io.ktor.server.application.ApplicationCall
import io.ktor.server.response.header
import io.ktor.server.response.respondBytesWriter
import io.ktor.server.response.respondText
import io.ktor.http.HttpStatusCode
import io.ktor.server.request.path
import io.ktor.server.response.respond
import io.ktor.server.routing.Route
import io.ktor.server.routing.get
import io.ktor.server.routing.post
import io.ktor.server.websocket.webSocket
import io.ktor.websocket.CloseReason
import io.ktor.websocket.close
import io.ktor.server.routing.route
import kotlin.time.Duration
import kotlin.time.Duration.Companion.seconds
import kotlinx.coroutines.channels.ReceiveChannel
import kotlinx.coroutines.coroutineScope
import kotlinx.coroutines.currentCoroutineContext
import kotlinx.coroutines.ensureActive
import kotlinx.coroutines.flow.Flow
import kotlinx.coroutines.flow.produceIn
import kotlinx.serialization.KSerializer
import kotlinx.serialization.SerializationException
import kotlinx.serialization.json.JsonObject
import kotlinx.serialization.json.JsonPrimitive

internal const val MODELS_PATH = "/v1/models"
internal const val CHAT_COMPLETIONS_PATH = "/v1/chat/completions"
/** llama-server's one WebSocket: realtime audio in and spoken replies out. */
internal const val REALTIME_PATH = "/v1/realtime"
private const val EVERY_OTHER_PATH = "{...}"
private const val SDK_PATH_PREFIX = "/sdk/"
private const val NO_REALTIME_MODEL = "No model that answers llama-server's API is loaded."

/** The paths the SDK answers itself; another method on one of them is 405, whatever is loaded. */
private val SDK_PATHS = setOf(
    HEALTH_PATH, MODELS_PATH, CHAT_COMPLETIONS_PATH, LOAD_PATH, STATUS_PATH, UNLOAD_PATH, ENGINES_PATH,
)
internal val KEEP_ALIVE_INTERVAL = 15.seconds
private const val NO_CACHE = "no-cache"

/**
 * The OpenAI surface (architecture §4.2): a thin codec over [ChatService] and [ModelListing]. A failure before
 * a reply's first event is answered with its status; once a stream has started it travels as an error event.
 *
 * With [relay], a loaded model that serves llama-server's API answers every llama-server path itself, chat
 * completions included, as llama-server would; `/v1/models`, `/health` and `/sdk/v1/` stay the SDK's.
 */
internal class OpenAiRoutes(
    private val chat: ChatService,
    private val listing: ModelListing,
    private val keepAliveInterval: Duration = KEEP_ALIVE_INTERVAL,
    private val probeInterval: Duration = LIVENESS_PROBE_INTERVAL,
    private val relay: LlamaServerRelay? = null,
) {
    fun install(route: Route) {
        route.get(MODELS_PATH) { call.respondJson(ModelList.serializer(), listing.current()) }
        route.post(CHAT_COMPLETIONS_PATH) { call.answerChat() }
        if (relay != null) {
            route.webSocket(REALTIME_PATH) {
                if (relay.serving()) {
                    relay.relaySocket(this)
                } else {
                    close(CloseReason(CloseReason.Codes.CANNOT_ACCEPT, NO_REALTIME_MODEL))
                }
            }
            route.route(EVERY_OTHER_PATH) { handle { call.passOrRefuse(relay) } }
        }
    }

    private suspend fun ApplicationCall.answerChat() {
        val bytes = receiveBoundedBytes()
        if (relay != null) {
            loadNamedModel(bytes)?.let { refusal -> return respondError(refusal.toErrorReply()) }
            if (relay.serving()) return relay.relay(this, bytes)
        }
        val request = try {
            decodeChatRequest(bytes.decodeToString())
        } catch (refusal: TurboLLMException) {
            return respondError(refusal.toErrorReply())
        }
        if (request.stream) streamReply(request) else completeReply(request)
    }

    /**
     * With [ChatService.loadsOnRequest], loads the installed model the body names when it is not the loaded one, so a
     * llama.cpp model it loads answers this request already; the refusal when it cannot. A body that is not a request
     * is left for the decoder to refuse.
     */
    private suspend fun loadNamedModel(body: ByteArray): TurboLLMException? {
        if (!chat.loadsOnRequest) return null
        val model = modelNamedIn(body) ?: return null
        if (chat.isLoaded(model)) return null
        return try {
            chat.load(model)
            null
        } catch (refusal: TurboLLMException) {
            refusal
        }
    }

    /** A path the SDK does not answer itself: llama-server's, while a model that serves it is loaded. */
    private suspend fun ApplicationCall.passOrRefuse(relay: LlamaServerRelay) {
        val path = request.path()
        if (path in SDK_PATHS) return respond(HttpStatusCode.MethodNotAllowed)
        if (relay.serving() && !path.startsWith(SDK_PATH_PREFIX)) return relay.relay(this)
        respond(HttpStatusCode.NotFound)
    }

    private suspend fun ApplicationCall.completeReply(request: ChatCompletionRequest) {
        val completion = try {
            chat.complete(request)
        } catch (failure: Exception) {
            currentCoroutineContext().ensureActive()
            return respondError(failure.asReplyFailure().toErrorReply())
        }
        respondJson(ChatCompletion.serializer(), completion)
    }

    /** Waits for the reply's first event (a chunk, a ping or a failure) before committing to a status. */
    private suspend fun ApplicationCall.streamReply(request: ChatCompletionRequest) = coroutineScope {
        val events = replyEvents(request).produceIn(this)
        when (val first = events.receiveCatching().getOrNull()) {
            is StreamEvent.Failure -> respondError(first.error.toErrorReply())
            else -> respondEventStream(first, events, probeInterval)
        }
    }

    private fun replyEvents(request: ChatCompletionRequest): Flow<StreamEvent> =
        chat.stream(request).asStreamEvents().withKeepAlive(keepAliveInterval)
}

private suspend fun ApplicationCall.respondEventStream(
    first: StreamEvent?,
    rest: ReceiveChannel<StreamEvent>,
    probeInterval: Duration,
) {
    response.header(HttpHeaders.CacheControl, NO_CACHE)
    respondBytesWriter(ContentType.Text.EventStream) { SseWriter(this, probeInterval).relay(first, rest) }
}

private suspend fun <T> ApplicationCall.respondJson(serializer: KSerializer<T>, value: T) =
    respondText(sdkJson.encodeToString(serializer, value), ContentType.Application.Json)

private fun modelNamedIn(body: ByteArray): String? = try {
    ((sdkJson.parseToJsonElement(body.decodeToString()) as? JsonObject)?.get("model") as? JsonPrimitive)
        ?.takeIf { it.isString }?.content
} catch (_: SerializationException) {
    null
}

private fun decodeChatRequest(body: String): ChatCompletionRequest = try {
    sdkJson.decodeFromString(ChatCompletionRequest.serializer(), body)
} catch (malformed: IllegalArgumentException) {
    val reason = malformed.message.orEmpty()
    throw TurboLLMException.InvalidRequest(param = null, "The body is not a chat completion request: $reason")
}
