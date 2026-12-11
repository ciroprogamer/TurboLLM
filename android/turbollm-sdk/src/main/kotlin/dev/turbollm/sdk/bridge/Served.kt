package dev.turbollm.sdk.bridge

import dev.turbollm.core.CoreHeader
import dev.turbollm.core.CoreServeRequest
import dev.turbollm.core.CoreServedResponse
import dev.turbollm.core.CoreServedSocket
import dev.turbollm.core.CoreSocketMessage
import dev.turbollm.core.CoreUploadedFile

/**
 * One HTTP request for the loaded model's own server (llama-server's API on the in-app llama.cpp engine), as it
 * came: a multipart form's text fields travel in [body] as a JSON object, as llama-server reads them.
 */
internal class ServeCall(
    val method: String,
    val path: String,
    val query: String? = null,
    val headers: List<Pair<String, String>> = emptyList(),
    val body: ByteArray = ByteArray(0),
    val files: List<ServedFile> = emptyList(),
)

internal class ServedFile(val field: String, val filename: String, val contentType: String, val data: ByteArray)

/**
 * llama-server's answer: its status and headers, then a whole [body] or, when [isStream], chunks read with
 * [nextChunk]. [cancel] stops the request in llama-server; [close] frees the answer and stops a request still running.
 */
internal interface ServedReply : AutoCloseable {
    val status: Int
    val contentType: String
    val headers: List<Pair<String, String>>
    val isStream: Boolean
    val body: ByteArray

    /** The stream's next chunk as llama-server wrote it; null once it ended. Do not cancel a read in progress. */
    suspend fun nextChunk(): ByteArray?

    fun cancel()
}

internal fun ServeCall.toCore() = CoreServeRequest(
    method = method,
    path = path,
    query = query,
    headers = headers.map { (name, value) -> CoreHeader(name, value) },
    body = body,
    files = files.map { CoreUploadedFile(it.field, it.filename, it.contentType, it.data) },
)

/** A [ServedReply] over the core's response; reads map the core's failures as every other call does. */
internal class CoreServedReply(private val response: CoreServedResponse) : ServedReply {
    override val status: Int = response.status().toInt()
    override val contentType: String = response.contentType()
    override val headers: List<Pair<String, String>> = response.headers().map { it.name to it.value }
    override val isStream: Boolean = response.isStream()
    override val body: ByteArray get() = response.body()

    override suspend fun nextChunk(): ByteArray? = mappingCoreFailures { response.nextChunk() }

    override fun cancel() = response.cancel()

    override fun close() = response.close()
}

/** One WebSocket message. */
internal sealed interface SocketMessage {
    class Text(val text: String) : SocketMessage
    class Binary(val data: ByteArray) : SocketMessage
}

/**
 * A WebSocket session with the loaded model's own server (llama-server's `/v1/realtime`): its handler runs until the
 * session ends. [closeInput] ends it from the client's side, and an unload from the server's; [close] also frees it.
 */
internal interface ServedSocket : AutoCloseable {
    /** A client message for the server; false once the session ended. Does not wait. */
    fun send(message: SocketMessage): Boolean

    /** The server's next message; null once the session ended. */
    suspend fun next(): SocketMessage?

    /** The client is gone: the server stops reading and waiting, and [next] returns null. From any thread. */
    fun closeInput()
}

/** A [ServedSocket] over the core's session. */
internal class CoreSocket(private val socket: CoreServedSocket) : ServedSocket {
    override fun send(message: SocketMessage): Boolean = socket.send(
        when (message) {
            is SocketMessage.Text -> CoreSocketMessage.Text(message.text)
            is SocketMessage.Binary -> CoreSocketMessage.Binary(message.data)
        },
    )

    override suspend fun next(): SocketMessage? = when (val message = socket.next()) {
        is CoreSocketMessage.Text -> SocketMessage.Text(message.text)
        is CoreSocketMessage.Binary -> SocketMessage.Binary(message.data)
        null -> null
    }

    override fun closeInput() = socket.closeInput()

    override fun close() {
        socket.closeInput()
        socket.close()
    }
}
