package dev.turbollm.sdk.testing

import dev.turbollm.core.CoreGenerationParams
import dev.turbollm.sdk.Backend
import dev.turbollm.sdk.EngineId
import dev.turbollm.sdk.EngineInfo
import dev.turbollm.sdk.EngineKind
import dev.turbollm.sdk.EngineState
import dev.turbollm.sdk.LoadedModel
import dev.turbollm.sdk.ModelFormat
import dev.turbollm.sdk.api.ChatMessage
import dev.turbollm.sdk.bridge.EngineGateway
import dev.turbollm.sdk.bridge.GatewayStatus
import dev.turbollm.sdk.bridge.GenerationEvent
import dev.turbollm.sdk.bridge.LoadTarget
import dev.turbollm.sdk.bridge.ServeCall
import dev.turbollm.sdk.bridge.ServedReply
import dev.turbollm.sdk.bridge.ServedSocket
import dev.turbollm.sdk.bridge.SocketMessage
import java.util.concurrent.CopyOnWriteArrayList
import kotlinx.coroutines.CompletableDeferred
import kotlinx.coroutines.CoroutineScope
import kotlinx.coroutines.Job
import kotlinx.coroutines.channels.Channel
import kotlinx.coroutines.flow.Flow
import kotlinx.coroutines.flow.MutableStateFlow
import kotlinx.coroutines.flow.StateFlow

/**
 * A gateway whose loaded model serves llama-server's API, answering [serve] from [answer]: the relay and the typed
 * chat path without a native engine. [generate] is never expected; loads are not offered.
 */
internal class FakeServingGateway(
    loaded: LoadedModel? = servingModel(),
    var answer: (ServeCall) -> FakeServedReply = { FakeServedReply.json(200, "{}") },
    private val listed: List<EngineInfo> = emptyList(),
    private val usage: (EngineId) -> String? = { null },
    var socket: (ServeCall) -> ServedSocket = { FakeSocket() },
) : EngineGateway {
    private val published = MutableStateFlow<EngineState>(
        loaded?.let { EngineState.Ready(it, busy = false, queued = 0) } ?: EngineState.Idle,
    )
    val calls = CopyOnWriteArrayList<ServeCall>()
    val replies = CopyOnWriteArrayList<FakeServedReply>()

    override val state: StateFlow<EngineState> = published
    override val busy = false
    override val queued = 0

    override fun status() = GatewayStatus(published.value, busy, queued)

    override suspend fun load(target: LoadTarget): LoadedModel = error("no loads here")

    override fun loadInBackground(target: LoadTarget, scope: CoroutineScope): Job = error("no loads here")

    override suspend fun unload() {
        published.value = EngineState.Idle
    }

    override fun generate(messages: List<ChatMessage>, params: CoreGenerationParams): Flow<GenerationEvent> =
        error("a model that serves llama-server's API is never asked to generate")

    override suspend fun serve(call: ServeCall): ServedReply {
        calls += call
        return answer(call).also { replies += it }
    }

    override suspend fun openSocket(call: ServeCall): ServedSocket {
        calls += call
        return socket(call)
    }

    override fun engines(): List<EngineInfo> = listed

    override suspend fun serverUsage(engine: EngineId): String? = usage(engine)

    override fun resolve(format: ModelFormat, requested: EngineId?): EngineId = EngineId.LLAMA_CPP_CPU

    override suspend fun shutdown() = Unit

    companion object {
        const val MODEL_ID = "org/repo/model-Q4_K_M"

        fun servingModel(llamaServer: Boolean = true) = LoadedModel(
            id = MODEL_ID,
            path = "/models/$MODEL_ID.gguf",
            format = ModelFormat.GGUF,
            engine = EngineKind.LLAMA_CPP,
            contextSize = 4096,
            backend = Backend.CPU,
            notes = emptyList(),
            engineId = EngineId.LLAMA_CPP_CPU,
            llamaServer = llamaServer,
        )
    }
}

/** A scripted reply: a whole body, or chunks sent through [chunks] (closed to end the stream). */
internal class FakeServedReply(
    override val status: Int,
    override val contentType: String,
    override val headers: List<Pair<String, String>> = emptyList(),
    override val body: ByteArray = ByteArray(0),
    override val isStream: Boolean = false,
) : ServedReply {
    val chunks = Channel<ByteArray>(Channel.UNLIMITED)
    val cancelled = CompletableDeferred<Unit>()
    val closed = CompletableDeferred<Unit>()

    override suspend fun nextChunk(): ByteArray? {
        if (!isStream) return null
        return chunks.receiveCatching().getOrNull()
    }

    /** Ends the stream, as llama-server's does once a request is stopped. */
    override fun cancel() {
        cancelled.complete(Unit)
        chunks.close()
    }

    override fun close() {
        cancel()
        closed.complete(Unit)
    }

    companion object {
        fun json(status: Int, json: String, headers: List<Pair<String, String>> = emptyList()) =
            FakeServedReply(status, "application/json; charset=utf-8", headers, json.encodeToByteArray())

        fun events(vararg events: String) = FakeServedReply(200, "text/event-stream", isStream = true).apply {
            events.forEach { chunks.trySend(it.encodeToByteArray()) }
        }
    }
}

/** An engine session: what the client sent lands in [received]; [say] and [end] are the handler's side. */
internal class FakeSocket : ServedSocket {
    private val outgoing = Channel<SocketMessage>(Channel.UNLIMITED)
    val received = CopyOnWriteArrayList<SocketMessage>()
    val inputClosed = CompletableDeferred<Unit>()
    @Volatile var closed = false

    fun say(message: SocketMessage) {
        outgoing.trySend(message)
    }

    /** The handler closed the socket. */
    fun end() {
        outgoing.close()
    }

    override fun send(message: SocketMessage): Boolean {
        if (inputClosed.isCompleted) return false
        received += message
        return true
    }

    override suspend fun next(): SocketMessage? = outgoing.receiveCatching().getOrNull()

    override fun closeInput() {
        inputClosed.complete(Unit)
        outgoing.close()
    }

    override fun close() {
        closeInput()
        closed = true
    }
}

