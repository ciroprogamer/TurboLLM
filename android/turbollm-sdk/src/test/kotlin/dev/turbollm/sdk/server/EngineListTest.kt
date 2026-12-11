package dev.turbollm.sdk.server

import dev.turbollm.sdk.Backend
import dev.turbollm.sdk.EngineAvailability
import dev.turbollm.sdk.EngineId
import dev.turbollm.sdk.EngineInfo
import dev.turbollm.sdk.EngineKind
import dev.turbollm.sdk.ModelFormat
import dev.turbollm.sdk.internal.Clock
import dev.turbollm.sdk.models.LoadTargets
import dev.turbollm.sdk.models.ModelStore
import dev.turbollm.sdk.testing.FakeServingGateway
import io.ktor.client.request.get
import io.ktor.client.request.header
import io.ktor.client.statement.bodyAsText
import io.ktor.http.HttpHeaders
import io.ktor.server.testing.testApplication
import kotlinx.coroutines.CoroutineScope
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.SupervisorJob
import kotlinx.serialization.json.Json
import kotlinx.serialization.json.jsonArray
import kotlinx.serialization.json.jsonObject
import kotlinx.serialization.json.jsonPrimitive
import org.junit.Rule
import org.junit.Test
import org.junit.rules.TemporaryFolder
import java.io.File
import kotlin.test.assertEquals
import kotlin.test.assertFalse

private const val TOKEN = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
private const val PRETEND_BOUND_PORT = 6997
private const val USAGE = "version: 1.1.1 (build 0, commit be51313)\n\n----- common params -----\n\n-c, --ctx-size N\n"

/** The engine list carries llama-server's own help text for an engine that runs llama-server's engine. */
class EngineListTest {

    @get:Rule
    val temp = TemporaryFolder()

    private val root: File by lazy { temp.newFolder("models") }

    @Test
    fun anEngineThatRunsLlamaServerListsItsHelpTextAndOthersDoNot() = testApplication {
        val asked = mutableListOf<EngineId>()
        val gateway = FakeServingGateway(
            listed = listOf(
                engine(EngineId.LLAMA_CPP_CPU, EngineKind.LLAMA_CPP, ModelFormat.GGUF, EngineAvailability.Available),
                engine(EngineId.LITERT_LM, EngineKind.LITERT_LM, ModelFormat.LITERTLM, EngineAvailability.Available),
                engine(EngineId("off"), EngineKind.LLAMA_CPP, ModelFormat.GGUF, EngineAvailability.Unavailable("no")),
            ),
            usage = { engine ->
                asked += engine
                USAGE.takeIf { engine == EngineId.LLAMA_CPP_CPU }
            },
        )
        val store = ModelStore(root, Clock { 0 }, loadedModelId = { null })
        val loadScope = CoroutineScope(SupervisorJob() + Dispatchers.Default)
        val control = ControlRoutes(gateway, LoadTargets(store, root, allowLoadByPath = false, gateway), loadScope)
        application {
            installLocalServer(RequestPolicy(BearerAuth(TOKEN)) { PRETEND_BOUND_PORT }) { control.install(this) }
        }

        val body = client.get(ENGINES_PATH) {
            header(HttpHeaders.Host, "127.0.0.1:$PRETEND_BOUND_PORT")
            header(HttpHeaders.Authorization, "Bearer $TOKEN")
        }.bodyAsText()

        val listed = Json.parseToJsonElement(body).jsonObject.getValue("data").jsonArray.map { it.jsonObject }
        assertEquals(USAGE, listed[0].getValue("llamaServerHelp").jsonPrimitive.content)
        assertFalse("llamaServerHelp" in listed[1])
        assertFalse("llamaServerHelp" in listed[2])
        assertEquals(listOf(EngineId.LLAMA_CPP_CPU, EngineId.LITERT_LM), asked, "an engine that cannot run is not asked")
    }

    private fun engine(id: EngineId, kind: EngineKind, format: ModelFormat, availability: EngineAvailability) =
        EngineInfo(id, id.value, kind, setOf(format), setOf(Backend.CPU), availability)
}
