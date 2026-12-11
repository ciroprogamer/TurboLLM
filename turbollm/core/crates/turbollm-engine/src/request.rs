use std::collections::BTreeMap;
use std::path::PathBuf;

use crate::descriptor::Backend;
use crate::ids::{EngineId, ModelFormat, ModelRef};

/// What an engine needs to open one model file.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct LoadSpec {
    pub path: PathBuf,
    pub context_size: Option<u32>,
    pub threads: u32,
    /// The thread count the load asked for, if any: `threads` is the core's default otherwise.
    /// llama.cpp picks its own default (as llama-server does) when none was asked for.
    pub requested_threads: Option<u32>,
    pub backend: Backend,
    pub cache_dir: PathBuf,
    pub llama: LlamaSettings,
}

/// Where llama.cpp runs a model's layers (the llama.cpp fork's `docs/android-fork-guide.md`, section 4.5).
#[derive(Debug, Clone, Copy, PartialEq, Eq, Hash, Default)]
pub enum LlamaMode {
    /// The hybrid on a Mali GPU reached through OpenCL, the CPU everywhere else; or what `backend` asks.
    #[default]
    Auto,
    Cpu,
    /// Layers on the CPU, prompt batches on the GPU.
    Hybrid,
    /// Layers on the GPU (`gpu_layers` of them, all by default).
    Gpu,
}

/// The GPU API llama.cpp reaches a GPU through. `Auto` takes llama.cpp's default GPU device.
#[derive(Debug, Clone, Copy, PartialEq, Eq, Hash, Default)]
pub enum LlamaGpuApi {
    #[default]
    Auto,
    OpenCl,
    Vulkan,
}

/// How the KV cache claims its memory.
#[derive(Debug, Clone, Copy, PartialEq, Eq, Hash, Default)]
pub enum KvAllocation {
    /// llama.cpp's choice: it grows as the context fills on a GPU, and is claimed whole at load on the CPU.
    #[default]
    Default,
    /// Grows as the context fills, on the CPU too.
    Grow,
    /// Claimed whole at load: an out-of-memory shows at load, not mid-reply.
    Full,
}

/// The element type of the KV cache's keys or values.
#[derive(Debug, Clone, Copy, PartialEq, Eq, Hash, Default)]
pub enum KvCacheType {
    #[default]
    F16,
    Q8_0,
    Q4_0,
}

#[derive(Debug, Clone, Copy, PartialEq, Eq, Hash, Default)]
pub enum FlashAttention {
    #[default]
    Auto,
    Off,
    On,
}

/// The llama.cpp load settings. Every other engine ignores them.
#[derive(Debug, Clone, PartialEq, Eq, Hash)]
pub struct LlamaSettings {
    pub mode: LlamaMode,
    pub gpu_api: LlamaGpuApi,
    /// Layers on the GPU in `LlamaMode::Gpu`; `None` puts all of them there.
    pub gpu_layers: Option<u32>,
    pub kv_allocation: KvAllocation,
    pub kv_type_k: KvCacheType,
    pub kv_type_v: KvCacheType,
    pub flash_attention: FlashAttention,
    /// Tokens per prompt batch; `None` is llama.cpp's 512.
    pub batch_size: Option<u32>,
    /// Repacks the weights for the CPU's fastest kernels, in memory of its own; off, they stay in the file mapping.
    pub repack: bool,
    /// A DFlash-family draft that proposes tokens for the model to check in one batch (speculative
    /// decoding); `None` decodes one token at a time.
    pub draft_model: Option<PathBuf>,
    /// The most tokens the draft proposes per step, never more than its block; `None` is 4.
    pub draft_max: Option<u32>,
    /// llama-server's own command-line options, after the ones the settings above give, so they
    /// win: every llama-server option works in the app but those that download, open the network,
    /// run commands, write files or choose devices (the mode places the model).
    pub args: Vec<String>,
}

impl Default for LlamaSettings {
    fn default() -> Self {
        LlamaSettings {
            mode: LlamaMode::Auto,
            gpu_api: LlamaGpuApi::Auto,
            gpu_layers: None,
            kv_allocation: KvAllocation::Default,
            kv_type_k: KvCacheType::F16,
            kv_type_v: KvCacheType::F16,
            flash_attention: FlashAttention::Auto,
            batch_size: None,
            repack: true,
            draft_model: None,
            draft_max: None,
            args: Vec::new(),
        }
    }
}

/// A resolved load request: which model, from which file, on which engine.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct LoadTarget {
    pub model_ref: ModelRef,
    pub id: String,
    pub format: ModelFormat,
    pub engine: EngineId,
    pub path: PathBuf,
    pub context_size: Option<u32>,
    pub threads: Option<u32>,
    pub backend: Backend,
    pub llama: LlamaSettings,
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum Role {
    System,
    User,
    Assistant,
}

/// Text parts only: the chat layer refuses every other part before a request reaches an engine.
#[derive(Debug, Clone, PartialEq, Eq)]
pub enum MessageContent {
    Text(String),
    Parts(Vec<String>),
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct ChatMessage {
    pub role: Role,
    pub content: MessageContent,
}

/// Sampling and template settings of one generation (`GenerationParams.kt:8-16`).
#[derive(Debug, Clone, Default, PartialEq)]
pub struct GenerationParams {
    pub max_tokens: Option<u32>,
    pub temperature: Option<f32>,
    pub top_p: Option<f32>,
    pub top_k: Option<i32>,
    pub seed: Option<i64>,
    pub enable_thinking: bool,
    pub template_kwargs: BTreeMap<String, String>,
}

#[derive(Debug, Clone, PartialEq)]
pub struct GenerateRequest {
    pub messages: Vec<ChatMessage>,
    pub params: GenerationParams,
}
