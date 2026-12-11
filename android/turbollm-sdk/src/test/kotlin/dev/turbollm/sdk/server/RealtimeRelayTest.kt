package dev.turbollm.sdk.server

import dev.turbollm.sdk.api.TurboLLMException
import dev.turbollm.sdk.bridge.SocketMessage
import dev.turbollm.sdk.chat.ChatService
import dev.turbollm.sdk.chat.ModelResolver
import dev.turbollm.sdk.internal.Clock
import dev.turbollm.sdk.models.ModelStore
import dev.turbollm.sdk.testing.FakeServingGateway
import dev.turbollm.sdk.testing.FakeSocket
import io.ktor.client.plugins.websocket.WebSockets
import io.ktor.client.plugins.websocket.webSocket
import io.ktor.client.request.HttpRequestBuilder
import io.ktor.client.request.header
import io.ktor.http.HttpHeaders
import io.ktor.server.testing.ApplicationTestBuilder
import io.ktor.server.testing.testApplication
import io.ktor.websocket.CloseReason
import io.ktor.websocket.Frame
import io.ktor.websocket.readBytes
import io.ktor.websocket.readText
import io.ktor.websocket.send
import java.io.File
import kotlinx.coroutines.withTimeout
import org.junit.Assert.assertArrayEquals
import org.junit.Assert.assertEquals
import org.junit.Assert.assertNull
import org.junit.Assert.assertTrue
import org.junit.Assert.fail
import org.junit.Rule
import org.junit.Test
import org.junit.rules.TemporaryFolder

private const val TOKEN = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
private const val PRETEND_BOUND_PORT = 6997
private const val WAIT_MS = 5_000L

/**
 * llama-server's realtime WebSocket on the in-app llama.cpp engine: the client's frames reach the engine's session as
 * sent and its messages come back, either side's close ends the other's, and the bearer guards the handshake.
 */
class RealtimeRelayTest {

    @get:Rule
    val temp = TemporaryFolder()

    private val root: File by lazy { temp.newFolder("models") }
    private val session = FakeSocket()
    private val engines = FakeServingGateway(socket = { session })

    @Test
    fun framesGoBothWaysAsSentAndTheClientsCloseEndsTheEnginesSession() = realtimeTest {
        session.say(SocketMessage.Text("""{"type":"session.created"}"""))
        session.say(SocketMessage.Binary(byteArrayOf(1, 2, 3)))

        socketClient().webSocket("/v1/realtime?intent=conversation", request = { authorized() }) {
            assertEquals("""{"type":"session.created"}""", (incoming.receive() as Frame.Text).readText())
            assertArrayEquals(byteArrayOf(1, 2, 3), (incoming.receive() as Frame.Binary).readBytes())
            send("""{"type":"input_audio_buffer.append","audio":"AAAA"}""")
            send(Frame.Binary(true, byteArrayOf(9, 8)))
            withTimeout(WAIT_MS) { while (session.received.size < 2) kotlinx.coroutines.delay(10) }
        }

        withTimeout(WAIT_MS) { session.inputClosed.await() }
        val sent = session.received
        assertEquals("""{"type":"input_audio_buffer.append","audio":"AAAA"}""", (sent[0] as SocketMessage.Text).text)
        assertArrayEquals(byteArrayOf(9, 8), (sent[1] as SocketMessage.Binary).data)
        val call = engines.calls.single()
        assertEquals("/v1/realtime", call.path)
        assertEquals("intent=conversation", call.query)
        assertTrue("no bearer reaches llama-server", call.headers.none { it.first.equals(HttpHeaders.Authorization, true) })
        assertTrue("no handshake header reaches llama-server", call.headers.none { it.first.startsWith("Sec-WebSocket", true) })
        withTimeout(WAIT_MS) { while (!session.closed) kotlinx.coroutines.delay(10) }
    }

    @Test
    fun theEnginesCloseEndsTheClientsSocket() = realtimeTest {
        session.say(SocketMessage.Text("""{"type":"error"}"""))
        session.end()

        socketClient().webSocket("/v1/realtime", request = { authorized() }) {
            assertEquals("""{"type":"error"}""", (incoming.receive() as Frame.Text).readText())
            assertNull("the socket closed", withTimeout(WAIT_MS) { incoming.receiveCatching().getOrNull() })
            assertEquals(CloseReason.Codes.NORMAL, closeReason.await()?.knownReason)
        }
    }

    @Test
    fun aHandshakeWithoutTheBearerIsRefused() = realtimeTest {
        try {
            socketClient().webSocket("/v1/realtime", request = { header(HttpHeaders.Host, "127.0.0.1:$PRETEND_BOUND_PORT") }) {
                fail("the socket opened without the bearer")
            }
        } catch (_: Exception) {
            // the handshake was refused (401)
        }
        assertTrue("the engine was never asked", engines.calls.isEmpty())
    }

    @Test
    fun withNoModelThatServesLlamaServersApiTheSocketIsClosedSayingSo() = realtimeTest(
        FakeServingGateway(loaded = FakeServingGateway.servingModel(llamaServer = false)),
    ) {
        socketClient().webSocket("/v1/realtime", request = { authorized() }) {
            val reason = withTimeout(WAIT_MS) { closeReason.await() }
            assertEquals(CloseReason.Codes.CANNOT_ACCEPT, reason?.knownReason)
            assertEquals("No model that answers llama-server's API is loaded.", reason?.message)
        }
    }

    @Test
    fun aSessionTheEngineCannotOpenIsClosedWithItsReason() = realtimeTest(
        FakeServingGateway(socket = { throw TurboLLMException.EngineFailure("The in-app engine has no WebSocket at /v1/realtime.") }),
    ) {
        socketClient().webSocket("/v1/realtime", request = { authorized() }) {
            val reason = withTimeout(WAIT_MS) { closeReason.await() }
            assertEquals(CloseReason.Codes.INTERNAL_ERROR, reason?.knownReason)
            assertEquals("The in-app engine has no WebSocket at /v1/realtime.", reason?.message)
        }
    }

    private fun ApplicationTestBuilder.socketClient() = createClient { install(WebSockets) }

    private fun realtimeTest(
        gateway: FakeServingGateway = engines,
        block: suspend ApplicationTestBuilder.() -> Unit,
    ) = testApplication {
        val store = ModelStore(root, Clock { 0 }, loadedModelId = { null })
        val chat = ChatService(ModelResolver(store, gateway, autoLoadOnRequest = false), gateway)
        val routes = OpenAiRoutes(chat, ModelListing(store) { gateway.state.value }, relay = LlamaServerRelay(gateway))
        application {
            installLocalServer(RequestPolicy(BearerAuth(TOKEN)) { PRETEND_BOUND_PORT }) { routes.install(this) }
        }
        block()
    }

    private fun HttpRequestBuilder.authorized() {
        header(HttpHeaders.Host, "127.0.0.1:$PRETEND_BOUND_PORT")
        header(HttpHeaders.Authorization, "Bearer $TOKEN")
    }
}
