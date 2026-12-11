package dev.turbollm.sdk.chat

import dev.turbollm.sdk.FinishReason
import dev.turbollm.sdk.api.ChatCompletionRequest
import dev.turbollm.sdk.api.ChatMessage
import dev.turbollm.sdk.api.ChatRole
import dev.turbollm.sdk.api.ContentPart
import dev.turbollm.sdk.api.MessageContent
import dev.turbollm.sdk.api.TurboLLMException
import dev.turbollm.sdk.internal.Clock
import dev.turbollm.sdk.models.ModelStore
import dev.turbollm.sdk.testing.FakeServedReply
import dev.turbollm.sdk.testing.FakeServingGateway
import dev.turbollm.sdk.testing.FakeServingGateway.Companion.MODEL_ID
import kotlinx.coroutines.flow.toList
import kotlinx.coroutines.runBlocking
import kotlinx.serialization.json.Json
import kotlinx.serialization.json.JsonArray
import kotlinx.serialization.json.JsonObject
import kotlinx.serialization.json.JsonPrimitive
import kotlinx.serialization.json.jsonObject
import org.junit.Assert.assertEquals
import org.junit.Assert.assertTrue
import org.junit.Assert.fail
import org.junit.Rule
import org.junit.Test
import org.junit.rules.TemporaryFolder

/** The typed chat API on a model that serves llama-server's API: sent as JSON, read back into the SDK's types. */
class ServedChatTest {

    @get:Rule
    val temp = TemporaryFolder()

    private val engines = FakeServingGateway()
    private val chat by lazy {
        val store = ModelStore(temp.newFolder("models"), Clock { 0 }, loadedModelId = { null })
        ChatService(ModelResolver(store, engines, autoLoadOnRequest = false), engines)
    }

    @Test
    fun whatTheEnginePathRefusesIsSentToLlamaServerAsItIs() = runBlocking {
        engines.answer = { FakeServedReply.json(200, COMPLETION) }
        val image = Json.parseToJsonElement("""{"type":"image_url","image_url":{"url":"data:image/png;base64,AA"}}""")
        val request = request(
            ChatMessage(ChatRole.USER, MessageContent.Parts(listOf(ContentPart.Unsupported("image_url", image.jsonObject)))),
            ChatMessage(ChatRole.TOOL, MessageContent.Text("22 C"), toolCallId = "call_1"),
        ).copy(
            tools = Json.parseToJsonElement("""[{"type":"function","function":{"name":"get_weather"}}]"""),
            stop = listOf("a", "b", "c", "d", "e"),
            extra = JsonObject(mapOf("min_p" to JsonPrimitive(0.1), "temperature" to JsonPrimitive(0.3))),
        )

        chat.complete(request)

        val sent = Json.parseToJsonElement(engines.calls.single().body.decodeToString()).jsonObject
        assertEquals("/v1/chat/completions", engines.calls.single().path)
        assertEquals(JsonPrimitive(false), sent["stream"])
        assertEquals(JsonPrimitive(0.1), sent["min_p"])
        assertEquals("extra replaces a field of the same name", JsonPrimitive(0.3), sent["temperature"])
        assertTrue("extra" !in sent)
        assertEquals(5, (sent.getValue("stop") as JsonArray).size)
        val messages = sent.getValue("messages").toString()
        assertTrue(messages, messages.contains("data:image/png;base64,AA") && messages.contains("\"tool_call_id\":\"call_1\""))
        assertTrue(sent.getValue("tools").toString().contains("get_weather"))
    }

    @Test
    fun aReplyOfToolCallsIsReadWithEmptyContent() = runBlocking {
        engines.answer = { FakeServedReply.json(200, COMPLETION) }

        val completion = chat.complete(request(ChatMessage(ChatRole.USER, MessageContent.Text("hi"))))

        val choice = completion.choices.single()
        assertEquals(FinishReason.TOOL_CALLS, choice.finishReason)
        assertEquals("", choice.message.content)
        assertTrue(choice.message.toolCalls.toString().contains("get_weather"))
        assertEquals(12, completion.usage.promptTokens)
        assertEquals(3, completion.timings?.draftN)
    }

    @Test
    fun aStreamCutAnywhereIsReadEventByEvent() = runBlocking {
        val events = "data: {\"id\":\"c\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"m\"," +
            "\"choices\":[],\"prompt_progress\":{\"total\":10,\"cache\":2,\"processed\":6,\"time_ms\":100}}\n\n" +
            ": comment\n\n" +
            "data: {\"id\":\"c\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"m\"," +
            "\"choices\":[{\"index\":0,\"delta\":{\"content\":\"é!\"}}]}\r\n\r\n" +
            "data: [DONE]\n\n"
        val bytes = events.encodeToByteArray()
        engines.answer = {
            FakeServedReply.events().apply {
                bytes.toList().chunked(7).forEach { chunks.trySend(it.toByteArray()) }
                chunks.close()
            }
        }

        val chunks = chat.stream(request(ChatMessage(ChatRole.USER, MessageContent.Text("hi")), stream = true)).toList()

        assertEquals(2, chunks.size)
        assertEquals(40.0, chunks[0].promptProgress!!.tps, 0.001)
        assertEquals("é!", chunks[1].choices.single().delta.content)
        assertEquals(JsonPrimitive(true), Json.parseToJsonElement(engines.calls.single().body.decodeToString()).jsonObject["stream"])
    }

    @Test
    fun llamaServersErrorsBecomeTheSdksExceptions() = runBlocking {
        engines.answer = {
            FakeServedReply.json(400, """{"error":{"code":400,"message":"too long","type":"exceed_context_size_error"}}""")
        }
        try {
            chat.complete(request(ChatMessage(ChatRole.USER, MessageContent.Text("hi"))))
            fail("expected a refusal")
        } catch (refused: TurboLLMException.ContextLengthExceeded) {
            assertEquals("too long", refused.message)
        }

        engines.answer = { FakeServedReply.events("data: {\"error\":{\"code\":500,\"message\":\"boom\"}}\n\n") }
        try {
            chat.stream(request(ChatMessage(ChatRole.USER, MessageContent.Text("hi")), stream = true)).toList()
            fail("expected a failure")
        } catch (failed: TurboLLMException.EngineFailure) {
            assertEquals("boom", failed.message)
        }
    }

    @Test
    fun aRequestNamingAnotherModelTakesTheEnginePath() = runBlocking {
        try {
            chat.complete(request(ChatMessage(ChatRole.USER, MessageContent.Text("hi"))).copy(model = "other"))
            fail("expected a refusal")
        } catch (_: TurboLLMException.ModelNotFound) {
        }
        assertTrue(engines.calls.isEmpty())
    }

    @Test
    fun sseEventsJoinDataLinesAndSkipEverythingElse() {
        val events = SseEvents()

        val first = events.feed("event: x\ndata: a\ndata: b\nid: 1\n\n: c\n\ndata:".encodeToByteArray())
        val second = events.feed("d\n\n".encodeToByteArray())

        assertEquals(listOf("a\nb"), first)
        assertEquals(listOf("d"), second)
    }

    private fun request(vararg messages: ChatMessage, stream: Boolean = false) =
        ChatCompletionRequest(model = MODEL_ID, messages = messages.toList(), stream = stream)

    private companion object {
        const val COMPLETION = """{"id":"chatcmpl-1","object":"chat.completion","created":1,"model":"m",""" +
            """"choices":[{"index":0,"message":{"role":"assistant","content":null,"tool_calls":[{"id":"call_1",""" +
            """"type":"function","function":{"name":"get_weather","arguments":"{}"}}]},"finish_reason":"tool_calls"}],""" +
            """"usage":{"prompt_tokens":12,"completion_tokens":5,"total_tokens":17},""" +
            """"timings":{"prompt_n":12,"prompt_ms":10.0,"prompt_per_second":1200.0,"predicted_n":5,""" +
            """"predicted_ms":50.0,"predicted_per_second":100.0,"draft_n":3,"draft_n_accepted":2}}"""
    }
}
