package dev.turbollm.sdk.server

import dev.turbollm.sdk.api.TurboLLMException
import dev.turbollm.sdk.chat.ChatService
import dev.turbollm.sdk.chat.ModelResolver
import dev.turbollm.sdk.internal.Clock
import dev.turbollm.sdk.models.ModelStore
import dev.turbollm.sdk.testing.FakeServedReply
import dev.turbollm.sdk.testing.FakeServingGateway
import dev.turbollm.sdk.testing.FakeServingGateway.Companion.MODEL_ID
import io.ktor.client.request.HttpRequestBuilder
import io.ktor.client.request.forms.MultiPartFormDataContent
import io.ktor.client.request.forms.formData
import io.ktor.client.request.get
import io.ktor.client.request.header
import io.ktor.client.request.post
import io.ktor.client.request.request
import io.ktor.client.request.setBody
import io.ktor.client.statement.bodyAsText
import io.ktor.http.ContentType
import io.ktor.http.Headers
import io.ktor.http.HttpHeaders
import io.ktor.http.HttpMethod
import io.ktor.http.HttpStatusCode
import io.ktor.http.contentType
import io.ktor.server.testing.ApplicationTestBuilder
import io.ktor.server.testing.testApplication
import java.io.File
import kotlin.time.Duration
import kotlin.time.Duration.Companion.milliseconds
import kotlinx.coroutines.CoroutineScope
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.delay
import kotlinx.coroutines.launch
import kotlinx.serialization.json.Json
import kotlinx.serialization.json.jsonObject
import kotlinx.serialization.json.jsonPrimitive
import org.junit.Assert.assertArrayEquals
import org.junit.Assert.assertEquals
import org.junit.Assert.assertNull
import org.junit.Assert.assertTrue
import org.junit.Rule
import org.junit.Test
import org.junit.rules.TemporaryFolder

private const val TOKEN = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
private const val PRETEND_BOUND_PORT = 6997

/** These tests assert exact bytes; probes have their own test. */
private val NO_LIVENESS_PROBES = Duration.INFINITE

/** A model that serves llama-server's API: every llama-server path reaches it as sent, and its reply comes back as is. */
class LlamaServerRelayTest {

    @get:Rule
    val temp = TemporaryFolder()

    private val root: File by lazy { temp.newFolder("models") }
    private val engines = FakeServingGateway()

    @Test
    fun aChatCompletionReachesLlamaServerAsSentAndItsReplyComesBackAsIs() = relayTest {
        val sent = """{"model":"x","messages":[{"role":"user","content":"hi"}],"tools":[{"type":"function"}],"min_p":0.1}"""
        val reply = """{"choices":[{"message":{"content":null,"tool_calls":[]},"finish_reason":"tool_calls"}]}"""
        engines.answer = { FakeServedReply.json(200, reply, listOf("X-Slot" to "0")) }

        val response = client.post("/v1/chat/completions") { authorizedJson(sent) }

        assertEquals(HttpStatusCode.OK, response.status)
        assertEquals(reply, response.bodyAsText())
        assertEquals("0", response.headers["X-Slot"])
        assertEquals(ContentType.Application.Json, response.contentType()?.withoutParameters())
        val call = engines.calls.single()
        assertEquals("POST", call.method)
        assertEquals("/v1/chat/completions", call.path)
        assertEquals(sent, call.body.decodeToString())
    }

    @Test
    fun theBearerAndTheConnectionsOwnHeadersNeverReachLlamaServer() = relayTest {
        client.post("/v1/chat/completions") {
            authorizedJson("{}")
            header("X-Custom", "kept")
        }

        val names = engines.calls.single().headers.map { it.first.lowercase() }
        assertTrue(names.toString(), "x-custom" in names && "content-type" in names)
        assertTrue(names.toString(), "authorization" !in names && "host" !in names && "content-length" !in names)
    }

    @Test
    fun everyOtherLlamaServerPathPassesThroughWithItsQuery() = relayTest {
        engines.answer = { FakeServedReply.json(200, """{"path":"${it.path}"}""") }

        val embeddings = client.post("/v1/embeddings") { authorizedJson("""{"input":"hi"}""") }
        val slots = client.get("/slots?fail_on_no_slot=1") { authorized() }
        val deleted = client.request("/lora-adapters") { method = HttpMethod.Delete; authorized() }

        assertEquals("""{"path":"/v1/embeddings"}""", embeddings.bodyAsText())
        assertEquals("""{"path":"/slots"}""", slots.bodyAsText())
        assertEquals(HttpStatusCode.OK, deleted.status)
        assertEquals(listOf(null, "fail_on_no_slot=1", null), engines.calls.map { it.query })
        assertEquals(listOf("POST", "GET", "DELETE"), engines.calls.map { it.method })
    }

    @Test
    fun llamaServersErrorsComeBackWithTheirStatusAndBody() = relayTest {
        val error = """{"error":{"code":400,"message":"bad","type":"invalid_request_error"}}"""
        engines.answer = { FakeServedReply.json(400, error) }

        val response = client.post("/v1/completions") { authorizedJson("{}") }

        assertEquals(HttpStatusCode.BadRequest, response.status)
        assertEquals(error, response.bodyAsText())
    }

    @Test
    fun aReplyNeverCarriesACorsHeader() = relayTest {
        engines.answer = { FakeServedReply.json(200, "{}", listOf("Access-Control-Allow-Origin" to "*")) }

        val response = client.get("/props") { authorized() }

        assertNull(response.headers[HttpHeaders.AccessControlAllowOrigin])
    }

    @Test
    fun theSdksOwnPathsStayTheSdks() = relayTest {
        val models = client.get("/v1/models") { authorized() }
        val wrongMethod = client.get("/v1/chat/completions") { authorized() }
        val sdkPath = client.get("/sdk/v1/nothing") { authorized() }

        assertEquals(HttpStatusCode.OK, models.status)
        assertTrue(models.bodyAsText().contains(""""object":"list""""))
        assertEquals(HttpStatusCode.MethodNotAllowed, wrongMethod.status)
        assertEquals(HttpStatusCode.NotFound, sdkPath.status)
        assertTrue(engines.calls.isEmpty())
    }

    @Test
    fun withNoModelThatServesItALlamaServerPathIsNotFound() = relayTest(FakeServingGateway(loaded = null)) {
        val response = client.post("/v1/embeddings") { authorizedJson("{}") }

        assertEquals(HttpStatusCode.NotFound, response.status)
        assertTrue(response.bodyAsText().contains("only a GGUF model on llama.cpp serves them"))
    }

    @Test
    fun aModelWithoutAServerOfItsOwnGetsNothingPassed() =
        relayTest(FakeServingGateway(loaded = FakeServingGateway.servingModel(llamaServer = false))) {
            val response = client.get("/props") { authorized() }

            assertEquals(HttpStatusCode.NotFound, response.status)
        }

    @Test
    fun aStreamIsRelayedChunkByChunkAsLlamaServerWroteIt() = relayTest {
        val first = "data: {\"a\":1}\n\n"
        val second = "data: {\"b\":\"é\"}\n\ndata: [DONE]\n\n"
        engines.answer = { FakeServedReply.events(first, second).apply { chunks.close() } }

        val response = client.post("/v1/chat/completions") { authorizedJson("""{"stream":true}""") }

        assertEquals(HttpStatusCode.OK, response.status)
        assertEquals(ContentType.Text.EventStream, response.contentType()?.withoutParameters())
        assertEquals("no-cache", response.headers[HttpHeaders.CacheControl])
        assertEquals(first + second, response.bodyAsText())
        engines.replies.single().closed.await()
    }

    @Test
    fun aSilentStreamIsProbedOnlyBetweenWholeEvents() = relayTest(probe = 20.milliseconds) {
        val reply = FakeServedReply.events()
        engines.answer = { reply }
        CoroutineScope(Dispatchers.Default).launch {
            reply.chunks.send("data: {\"half\":".encodeToByteArray())
            delay(120)
            reply.chunks.send("1}\n\n".encodeToByteArray())
            delay(120)
            reply.chunks.close()
        }

        val body = client.post("/v1/chat/completions") { authorizedJson("""{"stream":true}""") }.bodyAsText()

        assertTrue(body, body.startsWith("data: {\"half\":1}\n\n"))
        assertTrue(body, body.removePrefix("data: {\"half\":1}\n\n").let { it.isNotEmpty() && it.replace(":\n\n", "").isEmpty() })
    }

    @Test
    fun aMultipartFormReachesLlamaServerAsItsOwnHttpLayerTurnsOne() = relayTest {
        val audio = byteArrayOf(1, 2, 3, 0, -1)

        client.post("/v1/audio/transcriptions") {
            authorized()
            setBody(
                MultiPartFormDataContent(
                    formData {
                        append("model", "whisper")
                        append("language", "en")
                        append("language", "fr")
                        append(
                            "file",
                            audio,
                            Headers.build {
                                append(HttpHeaders.ContentType, "audio/wav")
                                append(HttpHeaders.ContentDisposition, "filename=\"clip.wav\"")
                            },
                        )
                    },
                ),
            )
        }

        val call = engines.calls.single()
        val fields = Json.parseToJsonElement(call.body.decodeToString()).jsonObject
        assertEquals("whisper", fields.getValue("model").jsonPrimitive.content)
        assertEquals("""["en","fr"]""", fields.getValue("language").toString())
        val file = call.files.single()
        assertEquals("file", file.field)
        assertEquals("clip.wav", file.filename)
        assertEquals("audio/wav", file.contentType)
        assertArrayEquals(audio, file.data)
        assertTrue(call.headers.none { it.first.equals(HttpHeaders.ContentType, ignoreCase = true) })
    }

    @Test
    fun aMultipartFormOnTheSdksOwnChatPathIsStillAnUnsupportedMediaType() = relayTest {
        val response = client.post("/v1/chat/completions") {
            authorized()
            setBody(MultiPartFormDataContent(formData { append("model", "x") }))
        }

        assertEquals(HttpStatusCode.UnsupportedMediaType, response.status)
    }

    @Test
    fun aServeThatFailsIsAnsweredWithTheSdksError() = relayTest {
        engines.answer = { throw TurboLLMException.ModelNotLoaded("gone") }

        val response = client.post("/v1/chat/completions") { authorizedJson("{}") }

        assertEquals(HttpStatusCode.Conflict, response.status)
        val error = Json.parseToJsonElement(response.bodyAsText()).jsonObject.getValue("error").jsonObject
        assertEquals("gone", error.getValue("message").jsonPrimitive.content)
    }

    private fun relayTest(
        gateway: FakeServingGateway = engines,
        probe: Duration = NO_LIVENESS_PROBES,
        block: suspend ApplicationTestBuilder.() -> Unit,
    ) = testApplication {
        val store = ModelStore(root, Clock { 0 }, loadedModelId = { null })
        val chat = ChatService(ModelResolver(store, gateway, autoLoadOnRequest = false), gateway)
        val relay = LlamaServerRelay(gateway, probe)
        val routes = OpenAiRoutes(chat, ModelListing(store) { gateway.state.value }, relay = relay)
        application {
            installLocalServer(RequestPolicy(BearerAuth(TOKEN)) { PRETEND_BOUND_PORT }) { routes.install(this) }
        }
        block()
    }

    private fun HttpRequestBuilder.authorized() {
        header(HttpHeaders.Host, "127.0.0.1:$PRETEND_BOUND_PORT")
        header(HttpHeaders.Authorization, "Bearer $TOKEN")
    }

    private fun HttpRequestBuilder.authorizedJson(json: String) {
        authorized()
        header(HttpHeaders.ContentType, ContentType.Application.Json.toString())
        setBody(json)
    }
}
