package dev.turbollm.sdk.models

import dev.turbollm.sdk.EngineId
import dev.turbollm.sdk.LoadOptions
import dev.turbollm.sdk.ModelFormat
import dev.turbollm.sdk.ModelRef
import dev.turbollm.sdk.api.TurboLLMException
import dev.turbollm.sdk.bridge.EngineGateway
import dev.turbollm.sdk.bridge.LoadTarget
import java.io.File
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.withContext

/**
 * Turns a [ModelRef] and its [LoadOptions] into the [LoadTarget] the engines load: an installed, complete
 * model by its id, or (only with [allowLoadByPath]) a checked file by path. A file under [root] keeps its
 * installed id; one outside it is known by its absolute path, as `/v1/models` lists it.
 */
internal class LoadTargets(
    private val store: ModelStore,
    private val root: File,
    private val allowLoadByPath: Boolean,
    private val engines: EngineGateway,
) {
    suspend fun of(ref: ModelRef, options: LoadOptions): LoadTarget {
        requirePositive(options.contextSize, "contextSize")
        requirePositive(options.threads, "threads")
        requirePositive(options.llama.batchSize, "llama.batchSize")
        requireNotNegative(options.llama.gpuLayers, "llama.gpuLayers")
        requirePositive(options.llama.draftMax, "llama.draftMax")
        return withContext(Dispatchers.IO) {
            val checked = options.withCheckedDraft().withCheckedArgs()
            when (ref) {
                is ModelRef.Installed -> installedTarget(ref, checked)
                is ModelRef.File -> fileTarget(ref, checked)
            }
        }
    }

    /** A draft is always named by its path, so it needs [allowLoadByPath], and it must be a loadable GGUF. */
    private fun LoadOptions.withCheckedDraft(): LoadOptions {
        val draft = llama.draftModel ?: return this
        if (!allowLoadByPath) throw TurboLLMException.LoadByPathDisabled("Loading a draft model needs loading by path.")
        val loadable = try {
            loadableModelFile(draft)
        } catch (refused: TurboLLMException.InvalidRequest) {
            throw TurboLLMException.InvalidRequest(DRAFT_PARAM, "The draft model: ${refused.message}")
        }
        if (loadable.format != ModelFormat.GGUF) {
            throw TurboLLMException.InvalidRequest(DRAFT_PARAM, "The draft model must be a GGUF file.")
        }
        return copy(llama = llama.copy(draftModel = loadable.file.path))
    }

    /**
     * llama-server's options can name files to read (`--mmproj`, `--lora`, `--chat-template-file`, ...). Without
     * [allowLoadByPath], every option that is a path, absolute or naming a file that exists, must be under the root.
     */
    private fun LoadOptions.withCheckedArgs(): LoadOptions {
        if (allowLoadByPath) return this
        val outside = llama.args.asSequence()
            .flatMap { sequenceOf(it, it.substringAfter('=', "")) }
            .firstOrNull { it.isNotEmpty() && namesFileOutsideRoot(it) }
        if (outside != null) {
            throw TurboLLMException.LoadByPathDisabled(
                "The llama.cpp option '$outside' names a file outside the model root; reading it needs loading by path.",
            )
        }
        return this
    }

    private fun namesFileOutsideRoot(arg: String): Boolean {
        val file = File(arg)
        if (!file.isAbsolute && !file.exists()) return false
        val real = runCatching { file.toPath().toRealPath().toFile() }.getOrElse { file.absoluteFile }
        val realRoot = root.takeIf { it.isDirectory }?.toPath()?.toRealPath()?.toFile() ?: return true
        return !real.startsWith(realRoot)
    }

    private fun installedTarget(ref: ModelRef.Installed, options: LoadOptions): LoadTarget {
        val model = store.list().firstOrNull { it.id == ref.id && it.complete }
            ?: throw TurboLLMException.ModelNotFound("No installed, complete model has the id '${ref.id}'.")
        val engine = engines.resolve(model.format, options.engine)
        return options.toTarget(ref, model.id, model.format, File(model.path), engine)
    }

    private fun fileTarget(ref: ModelRef.File, options: LoadOptions): LoadTarget {
        if (!allowLoadByPath) throw TurboLLMException.LoadByPathDisabled()
        val loadable = loadableModelFile(ref.path)
        val engine = engines.resolve(loadable.format, options.engine)
        return options.toTarget(ref, idOf(loadable.file), loadable.format, loadable.file, engine)
    }

    /** [file] is a real path (symlinks resolved), so it is compared with the root's real path. */
    private fun idOf(file: File): String {
        val realRoot = root.takeIf { it.isDirectory }?.toPath()?.toRealPath()?.toFile()
        return if (realRoot != null && file.startsWith(realRoot)) modelId(realRoot, file) else file.path
    }

    private fun LoadOptions.toTarget(ref: ModelRef, id: String, format: ModelFormat, file: File, engine: EngineId) =
        LoadTarget(ref, id, format, file, contextSize, threads, backend, engine, llama)
}

private const val DRAFT_PARAM = "llama.draftModel"

private fun requireNotNegative(value: Int?, param: String) {
    if (value != null && value < 0) {
        throw TurboLLMException.InvalidRequest(param, "'$param' must be at least 0, but was $value.")
    }
}

private fun requirePositive(value: Int?, param: String) {
    if (value != null && value < 1) {
        throw TurboLLMException.InvalidRequest(param, "'$param' must be at least 1, but was $value.")
    }
}
