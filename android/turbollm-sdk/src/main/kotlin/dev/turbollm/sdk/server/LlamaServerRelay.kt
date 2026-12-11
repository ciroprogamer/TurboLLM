package dev.turbollm.sdk.server

import dev.turbollm.sdk.EngineState
import dev.turbollm.sdk.api.ErrorBody
import dev.turbollm.sdk.api.toErrorBody
import dev.turbollm.sdk.bridge.EngineGateway
import dev.turbollm.sdk.bridge.ServeCall
import dev.turbollm.sdk.bridge.ServedFile
import dev.turbollm.sdk.bridge.ServedReply
import dev.turbollm.sdk.bridge.ServedSocket
import dev.turbollm.sdk.bridge.SocketMessage
import dev.turbollm.sdk.internal.sdkJson
import io.ktor.http.BadContentTypeFormatException
import io.ktor.http.ContentType
import io.ktor.http.HttpHeaders
import io.ktor.http.HttpStatusCode
import io.ktor.http.content.PartData
import io.ktor.http.content.forEachPart
import io.ktor.server.application.ApplicationCall
import io.ktor.server.request.contentType
import io.ktor.server.request.httpMethod
import io.ktor.server.request.path
import io.ktor.server.request.queryString
import io.ktor.server.request.receiveMultipart
import io.ktor.server.response.header
import io.ktor.server.response.respondBytes
import io.ktor.server.response.respondBytesWriter
import io.ktor.server.websocket.DefaultWebSocketServerSession
import io.ktor.utils.io.ByteWriteChannel
import io.ktor.websocket.CloseReason
import io.ktor.websocket.Frame
import io.ktor.websocket.close
import io.ktor.websocket.readBytes
import io.ktor.websocket.readText
import io.ktor.utils.io.readRemaining
import io.ktor.utils.io.writeFully
import io.ktor.utils.io.writeStringUtf8
import kotlin.time.Duration
import kotlinx.coroutines.CoroutineStart
import kotlinx.coroutines.ExperimentalCoroutinesApi
import kotlinx.coroutines.NonCancellable
import kotlinx.coroutines.channels.Channel
import kotlinx.coroutines.channels.ChannelResult
import kotlinx.coroutines.coroutineScope
import kotlinx.coroutines.currentCoroutineContext
import kotlinx.coroutines.ensureActive
import kotlinx.coroutines.launch
import kotlinx.coroutines.selects.onTimeout
import kotlinx.coroutines.selects.select
import kotlinx.coroutines.withContext
import kotlinx.io.readByteArray
import kotlinx.serialization.json.JsonArray
import kotlinx.serialization.json.JsonElement
import kotlinx.serialization.json.JsonObject
import kotlinx.serialization.json.JsonPrimitive

private const val PROBE_FRAME = ":\n\n"
private const val NO_CACHE = "no-cache"

/**
 * Request headers llama-server never sees: the SDK's bearer, and what belongs to this connection, not the request.
 * Lowercase.
 */
private val UNFORWARDED_REQUEST_HEADERS = setOf(
    "authorization", "host", "connection", "content-length", "transfer-encoding", "keep-alive", "upgrade",
)
/** A WebSocket's handshake headers, which belong to this connection too. Lowercase. */
private const val WEBSOCKET_HEADER_PREFIX = "sec-websocket-"
/** A WebSocket close frame's reason holds at most 123 bytes. */
private const val CLOSE_REASON_MAX_CHARS = 120

/** Reply headers Ktor sets itself, or that this server never sends (no CORS headers, ever). Lowercase. */
private val UNFORWARDED_REPLY_HEADERS = setOf(
    "content-type", "content-length", "transfer-encoding", "connection", "keep-alive", "server",
)
private const val CORS_HEADER_PREFIX = "access-control-"

/**
 * Passes calls to the loaded model's own server when it has one ([dev.turbollm.sdk.LoadedModel.llamaServer]): the
 * in-app llama.cpp engine runs llama-server's engine, so every llama-server path is answered by llama-server's own
 * handlers, with its status, headers and bytes, re-encoded nowhere. A stream is relayed chunk by chunk, with the
 * same empty-comment liveness probes as the SDK's own streams, so a client that left stops its request.
 */
internal class LlamaServerRelay(
    private val engines: EngineGateway,
    private val probeInterval: Duration = LIVENESS_PROBE_INTERVAL,
) {
    /** True while the loaded model answers llama-server's API. */
    fun serving(): Boolean = (engines.state.value as? EngineState.Ready)?.model?.llamaServer == true

    /** Relays the call; [body] is its body when the route already read it. */
    suspend fun relay(call: ApplicationCall, body: ByteArray? = null) {
        val reply = try {
            engines.serve(call.toServeCall(body))
        } catch (failure: Exception) {
            currentCoroutineContext().ensureActive()
            return call.respondError(failure.asReplyFailure().toErrorReply())
        }
        reply.use { call.respondServed(it, probeInterval) }
    }

    /**
     * Relays a WebSocket session to llama-server's handler for its path (`/v1/realtime`): the client's frames go in
     * and the handler's come out, as they were sent, until either side ends it. A session that cannot open is closed
     * with the reason.
     */
    suspend fun relaySocket(session: DefaultWebSocketServerSession) {
        val socket = try {
            engines.openSocket(session.call.toSocketCall())
        } catch (failure: Exception) {
            currentCoroutineContext().ensureActive()
            val reason = (failure.message ?: "The session could not open.").take(CLOSE_REASON_MAX_CHARS)
            return session.close(CloseReason(CloseReason.Codes.INTERNAL_ERROR, reason))
        }
        socket.use { pump(session, it) }
    }

    private suspend fun pump(session: DefaultWebSocketServerSession, socket: ServedSocket) = coroutineScope {
        val toClient = launch {
            while (true) {
                when (val message = socket.next() ?: break) {
                    is SocketMessage.Text -> session.send(Frame.Text(message.text))
                    is SocketMessage.Binary -> session.send(Frame.Binary(true, message.data))
                }
            }
            // The handler ended the session: so does the client's side.
            session.close(CloseReason(CloseReason.Codes.NORMAL, ""))
        }
        try {
            for (frame in session.incoming) {
                val delivered = when (frame) {
                    is Frame.Text -> socket.send(SocketMessage.Text(frame.readText()))
                    is Frame.Binary -> socket.send(SocketMessage.Binary(frame.readBytes()))
                    else -> true
                }
                if (!delivered) break
            }
        } finally {
            // The client left, or the handler ended: the handler stops waiting and the reads end.
            socket.closeInput()
        }
        toClient.join()
    }
}

private fun ApplicationCall.toSocketCall(): ServeCall = ServeCall(
    method = request.httpMethod.value,
    path = request.path(),
    query = request.queryString().ifEmpty { null },
    headers = request.headers.entries()
        .filter { (name, _) ->
            val lower = name.lowercase()
            lower !in UNFORWARDED_REQUEST_HEADERS && !lower.startsWith(WEBSOCKET_HEADER_PREFIX)
        }
        .flatMap { (name, values) -> values.map { name to it } },
)

private suspend fun ApplicationCall.toServeCall(read: ByteArray?): ServeCall {
    val form = read == null && isMultipartForm()
    val (body, files) = when {
        read != null -> read to emptyList()
        form -> receiveBoundedForm()
        else -> receiveBoundedBytes() to emptyList()
    }
    return ServeCall(
        method = request.httpMethod.value,
        path = request.path(),
        query = request.queryString().ifEmpty { null },
        headers = request.headers.entries()
            .filter { (name, _) -> name.lowercase() !in UNFORWARDED_REQUEST_HEADERS }
            // A form's fields reach llama-server as JSON, as its own HTTP layer turns them.
            .filter { (name, _) -> !form || !name.equals(HttpHeaders.ContentType, ignoreCase = true) }
            .flatMap { (name, values) -> values.map { name to it } },
        body = body,
        files = files,
    )
}

internal fun ApplicationCall.isMultipartForm(): Boolean = try {
    request.contentType().match(ContentType.MultiPart.FormData)
} catch (_: BadContentTypeFormatException) {
    false
}

/**
 * A multipart form as llama-server's own HTTP layer reads one: its text fields as a JSON object (a repeated field
 * becomes an array) and its files by field name, the last of a name winning. At most [MAX_REQUEST_BODY_BYTES] in all.
 */
private suspend fun ApplicationCall.receiveBoundedForm(): Pair<ByteArray, List<ServedFile>> {
    val fields = LinkedHashMap<String, MutableList<String>>()
    val files = LinkedHashMap<String, ServedFile>()
    var total = 0L
    fun count(bytes: Int) {
        total += bytes
        if (total > MAX_REQUEST_BODY_BYTES) throw RequestBodyTooLarge()
    }
    receiveMultipart(formFieldLimit = MAX_REQUEST_BODY_BYTES).forEachPart { part ->
        try {
            val name = part.name.orEmpty()
            when (part) {
                is PartData.FormItem -> {
                    count(part.value.length)
                    fields.getOrPut(name) { mutableListOf() }.add(part.value)
                }
                is PartData.FileItem -> {
                    val data = part.provider().readRemaining(MAX_REQUEST_BODY_BYTES + 1 - total).readByteArray()
                    count(data.size)
                    val type = part.contentType?.toString() ?: ContentType.Application.OctetStream.toString()
                    files[name] = ServedFile(name, part.originalFileName.orEmpty(), type, data)
                }
                else -> Unit
            }
        } finally {
            part.dispose()
        }
    }
    val json = JsonObject(
        fields.mapValues { (_, values) ->
            values.singleOrNull()?.let(::JsonPrimitive) ?: JsonArray(values.map(::JsonPrimitive))
        },
    )
    return sdkJson.encodeToString(JsonElement.serializer(), json).encodeToByteArray() to files.values.toList()
}

private suspend fun ApplicationCall.respondServed(reply: ServedReply, probeInterval: Duration) {
    for ((name, value) in reply.headers) {
        val lower = name.lowercase()
        if (lower !in UNFORWARDED_REPLY_HEADERS && !lower.startsWith(CORS_HEADER_PREFIX)) response.header(name, value)
    }
    val status = HttpStatusCode.fromValue(reply.status)
    val type = contentTypeOf(reply.contentType)
    if (!reply.isStream) return respondBytes(reply.body, type, status)
    if (response.headers[HttpHeaders.CacheControl] == null) response.header(HttpHeaders.CacheControl, NO_CACHE)
    val probes = type.match(ContentType.Text.EventStream)
    respondBytesWriter(type, status) { StreamRelay(this, reply, probes, probeInterval).run() }
}

private fun contentTypeOf(text: String): ContentType = try {
    if (text.isBlank()) ContentType.Application.OctetStream else ContentType.parse(text)
} catch (_: BadContentTypeFormatException) {
    ContentType.Application.OctetStream
}

/**
 * Writes llama-server's chunks as they come. Ktor CIO finds a client that left only when a write fails, so an event
 * stream's silences longer than [probeInterval] get an empty SSE comment, as [SseWriter] does: a client that left is
 * found within a few probes, and the request is stopped in llama-server. Probes go only between whole events.
 *
 * The chunks are read by a coroutine of their own that is never cancelled mid-read (a cancelled read loses its
 * chunk); it ends once [ServedReply.cancel] reaches llama-server.
 */
private class StreamRelay(
    private val channel: ByteWriteChannel,
    private val reply: ServedReply,
    private val probes: Boolean,
    private val probeInterval: Duration,
) {
    private var betweenEvents = true

    suspend fun run() = coroutineScope {
        val chunks = Channel<ByteArray>(Channel.RENDEZVOUS)
        val reader = launch(start = CoroutineStart.UNDISPATCHED) {
            val ended = runCatching {
                while (true) chunks.send(reply.nextChunk() ?: break)
            }
            chunks.close(ended.exceptionOrNull())
        }
        try {
            while (relayNextOrProbe(chunks)) continue
        } finally {
            reply.cancel()
            chunks.cancel()
            withContext(NonCancellable) { reader.join() }
        }
    }

    /** Writes the next chunk, or probes the client if none comes within [probeInterval]. False once the stream ends. */
    @OptIn(ExperimentalCoroutinesApi::class)
    private suspend fun relayNextOrProbe(chunks: Channel<ByteArray>): Boolean = select {
        chunks.onReceiveCatching { next -> relayed(next) }
        if (probes && betweenEvents) {
            onTimeout(probeInterval) {
                write(PROBE_FRAME.encodeToByteArray())
                true
            }
        }
    }

    private suspend fun relayed(next: ChannelResult<ByteArray>): Boolean {
        next.getOrNull()?.let { chunk ->
            write(chunk)
            betweenEvents = chunk.endsWithBlankLine()
            return true
        }
        next.exceptionOrNull()?.let { failure ->
            currentCoroutineContext().ensureActive()
            if (probes) writeFailure(failure)
        }
        return false
    }

    /** A failure after the status line, as llama-server sends one: an error event. */
    private suspend fun writeFailure(failure: Throwable) {
        val error = sdkJson.encodeToString(ErrorBody.serializer(), failure.asReplyFailure().toErrorBody())
        if (!betweenEvents) channel.writeStringUtf8("\n\n")
        channel.writeStringUtf8("data: $error\n\n")
        channel.flush()
    }

    private suspend fun write(bytes: ByteArray) {
        channel.writeFully(bytes)
        channel.flush()
    }
}

private fun ByteArray.endsWithBlankLine(): Boolean {
    val text = if (size > 4) copyOfRange(size - 4, size).decodeToString() else decodeToString()
    return text.endsWith("\n\n") || text.endsWith("\r\n\r\n")
}
