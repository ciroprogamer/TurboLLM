/// What a generation streams back, in order (`EngineEvent.kt:5-20`): any number of `PrefillProgress`
/// while the prompt is read (only from an engine that can tell), `Prefilled` once, before the first
/// `Text` or `Reasoning`; `Drafted` just before `Done` from a model with a draft; `Done` last.
#[derive(Debug, Clone, PartialEq)]
pub enum EngineEvent {
    /// How far the prefill has come: prompt tokens in the KV cache so far (the reused prefix
    /// included), the reused prefix, the prompt's size, and the milliseconds since the prefill began.
    PrefillProgress {
        processed: u32,
        cached: u32,
        total: u32,
        elapsed_ms: f64,
    },
    Prefilled {
        prompt_tokens: u32,
        prompt_ms: f64,
    },
    Text(String),
    Reasoning(String),
    /// Speculative decoding: the tokens the draft proposed during the reply, and how many of them
    /// the model kept.
    Drafted {
        proposed: u32,
        accepted: u32,
    },
    Done {
        reason: FinishReason,
        prompt_tokens: u32,
        completion_tokens: u32,
        prompt_ms: f64,
        gen_ms: f64,
    },
}

/// Why a reply ended. A cancelled reply has no client left to answer, so it has no reason here
/// (`TurboLLMTypes.kt:86-91` keeps `CANCELLED` on the Kotlin side only).
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum FinishReason {
    Stop,
    Length,
}
