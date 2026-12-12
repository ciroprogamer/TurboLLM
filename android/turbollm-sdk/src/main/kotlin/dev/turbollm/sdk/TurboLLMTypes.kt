package dev.turbollm.sdk

import dev.turbollm.sdk.api.TurboLLMException
import kotlinx.serialization.SerialName
import kotlinx.serialization.Serializable

sealed interface ModelRef {
    data class Installed(val id: String) : ModelRef

    /** Requires `TurboLLMConfig.allowLoadByPath`. */
    data class File(val path: String) : ModelRef
}

data class LoadOptions(
    /** null: min(4096, the model's trained context). */
    val contextSize: Int? = null,
    /** null: the performance-core count, clamped to 1..8. */
    val threads: Int? = null,
    val backend: Backend = Backend.AUTO,
    /** null: the first available engine that reads the file's format. */
    val engine: EngineId? = null,
    /** llama.cpp only; every other engine ignores it. */
    val llama: LlamaSettings = LlamaSettings(),
)

/**
 * For llama.cpp, with [LlamaSettings.mode] left on [LlamaMode.AUTO]: CPU runs on the CPU, GPU puts every layer on
 * the GPU. A GPU the device lacks, or one that cannot run the model, falls back to the CPU, with a note in
 * [LoadedModel.notes]; a model whose prompt batches run on the GPU (the hybrid) reports [GPU].
 */
enum class Backend { AUTO, CPU, GPU }

/** How llama.cpp places a model and sizes its KV cache (the llama.cpp fork's docs/android-fork-guide.md). */
@Serializable
data class LlamaSettings(
    val mode: LlamaMode = LlamaMode.AUTO,
    val gpuApi: LlamaGpuApi = LlamaGpuApi.AUTO,
    /** [LlamaMode.GPU]: the layers on the GPU; null puts all of them there. */
    val gpuLayers: Int? = null,
    val kvAllocation: KvAllocation = KvAllocation.DEFAULT,
    val kvTypeK: KvCacheType = KvCacheType.F16,
    /** A quantized V cache needs flash attention. */
    val kvTypeV: KvCacheType = KvCacheType.F16,
    val flashAttention: FlashAttention = FlashAttention.AUTO,
    /** Tokens per prompt batch; null is llama.cpp's 512. 1024 suits OpenCL. */
    val batchSize: Int? = null,
    /** Repacks the weights for the CPU's fastest kernels, in memory of its own; false keeps the file mapping. */
    val repack: Boolean = true,
    /**
     * A DFlash-family draft GGUF (DFlash, DSpark, ...) made for this model: it proposes tokens the model checks in one
     * batch (speculative decoding). A file that is not such a draft is left unused, with a note in [LoadedModel.notes].
     */
    val draftModel: String? = null,
    /** The most tokens the draft proposes per step, never more than its block; null is llama.cpp's default (3). */
    val draftMax: Int? = null,
    /**
     * llama-server's own options, as on its command line (`["--mmproj", "/path/mmproj.gguf", "--jinja", "-np", "2"]`):
     * every option llama-server takes, after the ones the fields above set, so a repeated option wins. Refused at load:
     * options that download (`-hf`), open the network or run commands (`--rpc`, the built-in tools), write files
     * (`--log-file`, `--slot-save-path`), or place the model on devices (`-ngl`, `-dev`: [mode] and [gpuLayers] do).
     * A file an option reads must exist, and outside the model root it needs `TurboLLMConfig.allowLoadByPath`.
     */
    val args: List<String> = emptyList(),
)

/** Where llama.cpp runs a model's layers. */
@Serializable
enum class LlamaMode {
    /** The hybrid on a Mali GPU reached through OpenCL, the CPU everywhere else. */
    @SerialName("auto") AUTO,
    @SerialName("cpu") CPU,
    /** Layers on the CPU, prompt batches on the GPU. */
    @SerialName("hybrid") HYBRID,
    /** Layers on the GPU ([LlamaSettings.gpuLayers] of them). */
    @SerialName("gpu") GPU,
}

/** The API llama.cpp reaches the GPU through; AUTO takes llama.cpp's default GPU device. */
@Serializable
enum class LlamaGpuApi {
    @SerialName("auto") AUTO,
    @SerialName("opencl") OPENCL,
    @SerialName("vulkan") VULKAN,
}

/** How the KV cache claims its memory. */
@Serializable
enum class KvAllocation {
    /** llama.cpp's choice: it grows as the context fills on a GPU, and is claimed whole at load on the CPU. */
    @SerialName("default") DEFAULT,
    /** Grows as the context fills, on the CPU too. */
    @SerialName("grow") GROW,
    /** Claimed whole at load: running out of memory shows at load, not mid-reply. */
    @SerialName("full") FULL,
}

@Serializable
enum class KvCacheType {
    @SerialName("f16") F16,
    @SerialName("q8_0") Q8_0,
    @SerialName("q4_0") Q4_0,
}

@Serializable
enum class FlashAttention {
    @SerialName("auto") AUTO,
    @SerialName("off") OFF,
    @SerialName("on") ON,
}

data class LoadedModel(
    val id: String,
    val path: String,
    val format: ModelFormat,
    val engine: EngineKind,
    val contextSize: Int,
    val backend: Backend,
    val notes: List<String>,
    val engineId: EngineId,
    /**
     * The model answers llama-server's HTTP API itself (the in-app llama.cpp engine runs llama-server's engine): the
     * local server passes every llama-server path to it, and [TurboLLM.chat] sends it the request as it is.
     */
    val llamaServer: Boolean = false,
)

/** Wire names match the TurboLLM daemon's model formats. */
@Serializable
enum class ModelFormat {
    @SerialName("gguf") GGUF,
    @SerialName("litertlm") LITERTLM,
}

/** Wire names match the TurboLLM daemon's engine kinds. */
@Serializable
enum class EngineKind {
    @SerialName("llama.cpp") LLAMA_CPP,
    @SerialName("litert-lm") LITERT_LM,
}

/** A stable id for one engine this SDK build hosts. Wire value = [value]. Open, so a new engine is one more value. */
@JvmInline
value class EngineId(val value: String) {
    companion object {
        val LLAMA_CPP_CPU = EngineId("llama.cpp-cpu")
        val LITERT_LM = EngineId("litert-lm")
    }
}

data class EngineInfo(
    val id: EngineId,
    /** For people: "llama.cpp (CPU)", "LiteRT-LM". */
    val name: String,
    /** The runtime family. Two ids can share a kind. */
    val kind: EngineKind,
    val formats: Set<ModelFormat>,
    /** What it can run on: CPU and/or GPU. Never AUTO. */
    val backends: Set<Backend>,
    val availability: EngineAvailability,
)

sealed interface EngineAvailability {
    data object Available : EngineAvailability
    data class Unavailable(val reason: String) : EngineAvailability
}

sealed interface EngineState {
    data object Idle : EngineState
    data class Loading(val model: ModelRef) : EngineState
    data class Ready(val model: LoadedModel, val busy: Boolean, val queued: Int) : EngineState
    data class Failed(val model: ModelRef, val error: TurboLLMException) : EngineState
}

/** [CANCELLED] never reaches the wire: a cancelled request has no client left to answer. */
@Serializable
enum class FinishReason {
    @SerialName("stop") STOP,
    @SerialName("length") LENGTH,
    @SerialName("cancelled") CANCELLED,

    /** The reply is tool calls (a model that serves llama-server's API, given `tools`). */
    @SerialName("tool_calls") TOOL_CALLS,
}

/** A Hugging Face failure. Kotlin API only: it is never sent over HTTP in M1. */
sealed class HfError(message: String, cause: Throwable? = null) : Exception(message, cause) {
    class AuthRequired(message: String = "Hugging Face needs a valid token for this repository.") : HfError(message)
    class Gated(message: String = "This repository is gated; accept its license on huggingface.co.") : HfError(message)
    class NotFound(message: String = "Not found on Hugging Face.") : HfError(message)
    class Unreachable(message: String, cause: Throwable? = null) : HfError(message, cause)
}
