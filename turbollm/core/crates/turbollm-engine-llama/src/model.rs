//! One open llama.cpp model: llama-server's own engine for it, running in this process (arch
//! 2.4.2). The load's settings become llama-server options, followed by the caller's own options so
//! those win; the placement (mode, GPU API, layers) travels beside them, because llama-server's
//! device options are refused in-app.

use std::ffi::{CString, c_void};
use std::panic::{self, AssertUnwindSafe};
use std::path::Path;
use std::sync::Arc;

use serde_json::Value;
use turbollm_engine::{
    AbortHook, AbortSignal, Backend, CancelFlag, EngineError, EventSink, FlashAttention,
    GenerateRequest, KvAllocation, KvCacheType, LlamaGpuApi, LlamaMode, LoadControl, LoadSpec,
    ModelInfo, ModelServer, NativeModel, ServeRequest, ServedBody,
};

use crate::api::{self, OpenRequest, Placement};
use crate::server::{LlamaServer, SharedServer};
use crate::{LlamaLog, SharedCalls, reply};

/// The context a load without a size gets at most (`LlamaCppEngine.kt:32`).
pub(crate) const DEFAULT_CONTEXT_SIZE: u32 = 4096;
/// Tokens a draft proposes per step when the load names none: measured faster than llama.cpp's
/// larger default for DFlash drafts on a CPU.
pub(crate) const DEFAULT_DRAFT_MAX: u32 = 4;
/// llama.cpp's logical batch (`common.h`, `n_batch`): a larger prompt batch raises it too.
const LLAMA_DEFAULT_BATCH: u32 = 2048;
/// llama.cpp's own log for the open server, beside the core's cache, rewritten by each load.
pub const ENGINE_LOG_FILE: &str = "llama-engine.log";
const LOAD_FAILED: &str = "llama.cpp could not load the model: ";
const LOAD_CANCELLED: &str = "The load was cancelled.";

/// The open server. Closing frees it on the engine thread; requests through `server()` may run on
/// any thread until then.
pub struct LlamaModel {
    server: Arc<LlamaServer>,
}

impl LlamaModel {
    pub(crate) fn open(
        calls: SharedCalls,
        spec: &LoadSpec,
        ctl: &LoadControl,
        log: &LlamaLog,
    ) -> Result<(LlamaModel, ModelInfo), EngineError> {
        let model_path = native_path(&spec.path)?;
        let args = launch_args(spec)?
            .into_iter()
            .map(|arg| {
                CString::new(arg).map_err(|_| load_failed("an option holds a NUL character"))
            })
            .collect::<Result<Vec<_>, _>>()?;
        let log_path = engine_log_path(&spec.cache_dir);
        let request = OpenRequest {
            model_path: &model_path,
            args: &args,
            placement: placement(spec),
            log_path: log_path.as_deref(),
            progress: Some(report_progress),
            progress_data: std::ptr::from_ref(ctl).cast_mut().cast::<c_void>(),
        };
        // SAFETY: `ctl` outlives the call, and the progress callback reads it as a `LoadControl`.
        let native = unsafe { calls.server_open(&request) }.map_err(load_failed)?;
        let mode = calls.server_mode(&native);
        let notes = calls.server_notes(&native);
        let server = LlamaServer::new(calls, native);
        if ctl.abort.is_aborted() {
            server.close();
            return Err(EngineError::ModelLoadFailed(LOAD_CANCELLED.to_owned()));
        }
        for line in note_lines(&notes) {
            log(&format!("placement: {line}"));
        }
        let shape = model_shape(&server);
        let info = ModelInfo {
            context_size: shape.context,
            trained_context: shape.trained.filter(|&n| n > 0),
            backend: match mode {
                api::TL_MODE_HYBRID | api::TL_MODE_GPU => Backend::Gpu,
                _ => Backend::Cpu,
            },
            notes: note_lines(&notes),
        };
        Ok((LlamaModel { server }, info))
    }
}

impl NativeModel for LlamaModel {
    fn generate(
        &mut self,
        req: &GenerateRequest,
        sink: &mut EventSink,
        abort: &AbortSignal,
    ) -> Result<(), EngineError> {
        reply::generate(&self.server, req, sink, abort)
    }

    /// A reply cancels its own request from the abort it is given; there is nothing else to stop.
    fn abort_hook(&self) -> AbortHook {
        Arc::new(|| {})
    }

    fn server(&self) -> Option<Arc<dyn ModelServer>> {
        Some(Arc::new(SharedServer(Arc::clone(&self.server))))
    }

    fn close(self) {
        self.server.close();
    }
}

/// llama-server's options for `spec`: the context, threads and the typed settings, then the
/// caller's own options, which win where they repeat one (llama.cpp keeps the last).
pub(crate) fn launch_args(spec: &LoadSpec) -> Result<Vec<String>, EngineError> {
    let llama = &spec.llama;
    let mut args = vec!["-c".to_owned(), context_size(spec).to_string()];
    if let Some(threads) = spec.requested_threads {
        args.extend(["-t".to_owned(), threads.to_string()]);
    }
    if llama.kv_type_k != KvCacheType::F16 {
        args.extend(["-ctk".to_owned(), kv_type(llama.kv_type_k).to_owned()]);
    }
    if llama.kv_type_v != KvCacheType::F16 {
        args.extend(["-ctv".to_owned(), kv_type(llama.kv_type_v).to_owned()]);
    }
    match llama.flash_attention {
        FlashAttention::Auto => {}
        FlashAttention::On => args.extend(["-fa".to_owned(), "on".to_owned()]),
        FlashAttention::Off => args.extend(["-fa".to_owned(), "off".to_owned()]),
    }
    if let Some(batch) = llama.batch_size {
        if batch > LLAMA_DEFAULT_BATCH {
            args.extend(["-b".to_owned(), batch.to_string()]);
        }
        args.extend(["-ub".to_owned(), batch.to_string()]);
    }
    if !llama.repack {
        args.push("--no-repack".to_owned());
    }
    if let Some(draft) = &llama.draft_model {
        let draft = std::path::absolute(draft).map_err(|error| load_failed(error.to_string()))?;
        let draft = draft
            .to_str()
            .ok_or_else(|| load_failed(format!("{} is not a UTF-8 path", draft.display())))?
            .to_owned();
        let draft_max = llama.draft_max.unwrap_or(DEFAULT_DRAFT_MAX);
        args.extend(["-md".to_owned(), draft]);
        args.extend(["--spec-draft-n-max".to_owned(), draft_max.to_string()]);
    }
    args.extend(llama.args.iter().cloned());
    Ok(args)
}

/// The caller's size, or the trained context capped at 4096 (`LlamaCppEngine.kt:82-90`), or 4096
/// when the header names none.
fn context_size(spec: &LoadSpec) -> u32 {
    spec.context_size
        .unwrap_or_else(|| match header_context(&spec.path) {
            0 => DEFAULT_CONTEXT_SIZE,
            trained => trained.min(DEFAULT_CONTEXT_SIZE),
        })
}

/// The trained context the GGUF header names, or 0 when it names none or cannot be read.
fn header_context(path: &Path) -> u32 {
    turbollm_gguf::parse_file(path, turbollm_gguf::MAX_HEADER_READ)
        .map_or(0, |meta| meta.native_ctx)
}

/// Where the layers run. With the mode left on `Auto`, a `Backend` other than `Auto` picks it:
/// the CPU, or every layer on the GPU.
pub(crate) fn placement(spec: &LoadSpec) -> Placement {
    let llama = &spec.llama;
    Placement {
        mode: match (llama.mode, spec.backend) {
            (LlamaMode::Auto, Backend::Auto) => api::TL_MODE_AUTO,
            (LlamaMode::Auto, Backend::Cpu) | (LlamaMode::Cpu, _) => api::TL_MODE_CPU,
            (LlamaMode::Auto, Backend::Gpu) | (LlamaMode::Gpu, _) => api::TL_MODE_GPU,
            (LlamaMode::Hybrid, _) => api::TL_MODE_HYBRID,
        },
        gpu_backend: match llama.gpu_api {
            LlamaGpuApi::Auto => api::TL_GPU_BACKEND_AUTO,
            LlamaGpuApi::OpenCl => api::TL_GPU_BACKEND_OPENCL,
            LlamaGpuApi::Vulkan => api::TL_GPU_BACKEND_VULKAN,
        },
        gpu_layers: llama
            .gpu_layers
            .map_or(-1, |layers| i32::try_from(layers).unwrap_or(i32::MAX)),
        kv_alloc: match llama.kv_allocation {
            KvAllocation::Default => api::TL_KV_ALLOC_DEFAULT,
            KvAllocation::Grow => api::TL_KV_ALLOC_GROW,
            KvAllocation::Full => api::TL_KV_ALLOC_FULL,
        },
    }
}

fn kv_type(kind: KvCacheType) -> &'static str {
    match kind {
        KvCacheType::F16 => "f16",
        KvCacheType::Q8_0 => "q8_0",
        KvCacheType::Q4_0 => "q4_0",
    }
}

/// `<cache dir>/llama-engine.log` when the cache dir exists; no file otherwise.
fn engine_log_path(cache_dir: &Path) -> Option<CString> {
    if !cache_dir.is_dir() {
        return None;
    }
    let path = cache_dir.join(ENGINE_LOG_FILE);
    CString::new(path.to_str()?).ok()
}

/// The context each request gets and the trained context, as llama-server's `/v1/models` reports
/// them; zero and none when it cannot say.
#[derive(Debug, Default, PartialEq, Eq)]
struct Shape {
    context: u32,
    trained: Option<u32>,
}

fn model_shape(server: &Arc<LlamaServer>) -> Shape {
    let request = ServeRequest {
        method: "GET".to_owned(),
        path: "/v1/models".to_owned(),
        ..ServeRequest::default()
    };
    let Ok(response) = server.answer(&request, CancelFlag::new()) else {
        return Shape::default();
    };
    match response.body {
        ServedBody::Full(body) if response.status == 200 => shape_of(&body),
        _ => Shape::default(),
    }
}

fn shape_of(body: &[u8]) -> Shape {
    let Ok(models) = serde_json::from_slice::<Value>(body) else {
        return Shape::default();
    };
    let meta = &models["data"][0]["meta"];
    let number = |key: &str| meta[key].as_u64().and_then(|n| u32::try_from(n).ok());
    Shape {
        context: number("n_ctx").unwrap_or(0),
        trained: number("n_ctx_train"),
    }
}

fn note_lines(notes: &str) -> Vec<String> {
    notes
        .lines()
        .map(str::trim)
        .filter(|line| !line.is_empty())
        .map(str::to_owned)
        .collect()
}

/// `tl_progress_fn`: feeds the stall watch. llama.cpp cannot stop a load part way; an aborted
/// load is closed once it returns.
unsafe extern "C" fn report_progress(progress: f32, data: *mut c_void) {
    // SAFETY: `data` is the `LoadControl` `LlamaModel::open` passed, alive for the load.
    let ctl = unsafe { &*data.cast::<LoadControl>() };
    let _ = panic::catch_unwind(AssertUnwindSafe(|| (ctl.progress)(progress)));
}

/// A model's path as the library takes it: absolute, as Kotlin passed `absolutePath`.
fn native_path(path: &Path) -> Result<CString, EngineError> {
    let absolute = std::path::absolute(path).map_err(|error| load_failed(error.to_string()))?;
    let text = absolute
        .to_str()
        .ok_or_else(|| load_failed(format!("{} is not a UTF-8 path", absolute.display())))?;
    CString::new(text).map_err(|error| load_failed(error.to_string()))
}

fn load_failed(reason: impl std::fmt::Display) -> EngineError {
    EngineError::ModelLoadFailed(format!("{LOAD_FAILED}{reason}"))
}

#[cfg(test)]
mod tests {
    use std::path::PathBuf;

    use turbollm_engine::LlamaSettings;

    use super::*;

    fn spec(llama: LlamaSettings) -> LoadSpec {
        LoadSpec {
            path: PathBuf::from("/no/such/model.gguf"),
            context_size: None,
            threads: 4,
            requested_threads: None,
            backend: Backend::Auto,
            cache_dir: PathBuf::from("/no/such/cache"),
            llama,
        }
    }

    #[test]
    fn a_default_load_asks_only_for_the_context() {
        assert_eq!(
            launch_args(&spec(LlamaSettings::default())).unwrap(),
            ["-c", "4096"]
        );
    }

    #[test]
    fn threads_are_passed_only_when_asked_for() {
        let mut asked = spec(LlamaSettings::default());
        asked.requested_threads = Some(6);
        asked.context_size = Some(8192);

        assert_eq!(launch_args(&asked).unwrap(), ["-c", "8192", "-t", "6"]);
    }

    #[test]
    fn typed_settings_become_llama_server_options_before_the_callers_own() {
        let llama = LlamaSettings {
            kv_type_k: KvCacheType::Q8_0,
            kv_type_v: KvCacheType::Q4_0,
            flash_attention: FlashAttention::On,
            batch_size: Some(4096),
            repack: false,
            draft_model: Some(PathBuf::from("/models/draft.gguf")),
            args: vec!["--spec-draft-n-max".to_owned(), "6".to_owned()],
            ..LlamaSettings::default()
        };

        assert_eq!(
            launch_args(&spec(llama)).unwrap(),
            [
                "-c",
                "4096",
                "-ctk",
                "q8_0",
                "-ctv",
                "q4_0",
                "-fa",
                "on",
                "-b",
                "4096",
                "-ub",
                "4096",
                "--no-repack",
                "-md",
                "/models/draft.gguf",
                "--spec-draft-n-max",
                "4",
                "--spec-draft-n-max",
                "6",
            ]
        );
    }

    #[test]
    fn a_small_prompt_batch_keeps_llama_cpps_logical_batch() {
        let llama = LlamaSettings {
            batch_size: Some(256),
            draft_max: Some(3),
            draft_model: Some(PathBuf::from("/d.gguf")),
            ..LlamaSettings::default()
        };

        assert_eq!(
            launch_args(&spec(llama)).unwrap(),
            [
                "-c",
                "4096",
                "-ub",
                "256",
                "-md",
                "/d.gguf",
                "--spec-draft-n-max",
                "3"
            ]
        );
    }

    #[test]
    fn the_mode_follows_the_backend_only_when_left_on_auto() {
        let mut load = spec(LlamaSettings::default());
        assert_eq!(placement(&load).mode, api::TL_MODE_AUTO);
        load.backend = Backend::Gpu;
        assert_eq!(placement(&load).mode, api::TL_MODE_GPU);
        load.backend = Backend::Cpu;
        assert_eq!(placement(&load).mode, api::TL_MODE_CPU);
        load.llama.mode = LlamaMode::Hybrid;
        assert_eq!(placement(&load).mode, api::TL_MODE_HYBRID);
    }

    #[test]
    fn placement_carries_the_gpu_api_layers_and_cache_growth() {
        let load = spec(LlamaSettings {
            mode: LlamaMode::Gpu,
            gpu_api: LlamaGpuApi::Vulkan,
            gpu_layers: Some(20),
            kv_allocation: KvAllocation::Grow,
            ..LlamaSettings::default()
        });

        assert_eq!(
            placement(&load),
            Placement {
                mode: api::TL_MODE_GPU,
                gpu_backend: api::TL_GPU_BACKEND_VULKAN,
                gpu_layers: 20,
                kv_alloc: api::TL_KV_ALLOC_GROW,
            }
        );
    }

    #[test]
    fn the_shape_is_read_from_llama_servers_model_list() {
        let body =
            br#"{"object":"list","data":[{"id":"m","meta":{"n_ctx":4096,"n_ctx_train":32768}}]}"#;

        assert_eq!(
            shape_of(body),
            Shape {
                context: 4096,
                trained: Some(32768)
            }
        );
        assert_eq!(shape_of(b"not json"), Shape::default());
    }

    #[test]
    fn no_log_file_is_named_without_a_cache_dir() {
        assert_eq!(engine_log_path(Path::new("/no/such/cache")), None);
        let dir = tempfile::tempdir().unwrap();
        let named = engine_log_path(dir.path()).unwrap();
        assert!(named.to_str().unwrap().ends_with(ENGINE_LOG_FILE));
    }
}
