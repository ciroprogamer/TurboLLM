//! A typed reply (`GenerateRequest` in, `EngineEvent`s out) from llama-server's own chat endpoint:
//! the request becomes an OpenAI chat completion streamed with the prompt's progress, and the
//! stream's events become the engine's. Runs on the model's engine thread.

use serde_json::{Map, Value, json};
use turbollm_engine::{
    AbortSignal, CancelFlag, EngineError, EngineEvent, EventSink, FinishReason, GenerateRequest,
    InvalidReason, ResponseChunks, ServeRequest, ServedBody,
};

use crate::server::LlamaServer;
use crate::wire;

const CHAT_PATH: &str = "/v1/chat/completions";
const READING_FAILED: &str = "llama.cpp sent a reply this core could not read: ";

/// Streams one reply into `sink`: the prefill's progress, Prefilled, reasoning and text deltas,
/// Drafted when a draft ran, then Done. A raised `abort`, or a consumer that went away, ends it
/// `Cancelled`.
pub(crate) fn generate(
    server: &std::sync::Arc<LlamaServer>,
    req: &GenerateRequest,
    sink: &mut EventSink,
    abort: &AbortSignal,
) -> Result<(), EngineError> {
    if abort.is_aborted() {
        return Err(EngineError::reply_cancelled());
    }
    let cancel = CancelFlag::new();
    let flag = cancel.clone();
    abort.add_hook(std::sync::Arc::new(move || flag.cancel()));
    let request = ServeRequest {
        method: "POST".to_owned(),
        path: CHAT_PATH.to_owned(),
        headers: vec![("Content-Type".to_owned(), "application/json".to_owned())],
        body: chat_request(req).to_string().into_bytes(),
        ..ServeRequest::default()
    };
    let response = server.answer(&request, cancel.clone())?;
    let mut reply = Reply {
        sink,
        abort,
        cancel,
        prefill: None,
        prefilled: false,
    };
    match response.body {
        ServedBody::Full(body) => Err(reply.unless_aborted(failure_of(response.status, &body))),
        ServedBody::Stream(chunks) if (200..300).contains(&response.status) => reply.stream(chunks),
        ServedBody::Stream(mut chunks) => {
            let mut body = Vec::new();
            while let Ok(Some(chunk)) = chunks.next_chunk() {
                body.extend_from_slice(&chunk);
            }
            Err(reply.unless_aborted(failure_of(response.status, &body)))
        }
    }
}

/// The chat completion for `req`. Only the sampling settings the caller set are sent, so llama.cpp
/// fills the rest from the model's own recommendations and its defaults, as llama-server does.
pub(crate) fn chat_request(req: &GenerateRequest) -> Value {
    let params = &req.params;
    let mut body = Map::new();
    body.insert("messages".to_owned(), wire::messages(req));
    body.insert("stream".to_owned(), Value::Bool(true));
    body.insert("return_progress".to_owned(), Value::Bool(true));
    body.insert("timings_per_token".to_owned(), Value::Bool(false));
    if let Some(max_tokens) = params.max_tokens {
        body.insert("max_tokens".to_owned(), json!(max_tokens));
    }
    if let Some(temperature) = params.temperature {
        body.insert("temperature".to_owned(), json!(temperature));
    }
    if let Some(top_p) = params.top_p {
        body.insert("top_p".to_owned(), json!(top_p));
    }
    if let Some(top_k) = params.top_k {
        body.insert("top_k".to_owned(), json!(top_k));
    }
    if let Some(seed) = params.seed {
        body.insert("seed".to_owned(), json!(seed));
    }
    let mut kwargs = Map::new();
    kwargs.insert(
        "enable_thinking".to_owned(),
        Value::Bool(params.enable_thinking),
    );
    for (key, value) in &params.template_kwargs {
        // Each value is already JSON (`LlamaWire.kt`); one that is not is sent as the text it is.
        let parsed = serde_json::from_str(value).unwrap_or_else(|_| Value::String(value.clone()));
        kwargs.insert(key.clone(), parsed);
    }
    body.insert("chat_template_kwargs".to_owned(), Value::Object(kwargs));
    Value::Object(body)
}

/// The engine error for a refused request, from llama-server's error body.
pub(crate) fn failure_of(status: u16, body: &[u8]) -> EngineError {
    let parsed: Value = serde_json::from_slice(body).unwrap_or(Value::Null);
    let error = parsed.get("error").unwrap_or(&parsed);
    let message = error
        .get("message")
        .and_then(Value::as_str)
        .map(str::to_owned)
        .unwrap_or_else(|| String::from_utf8_lossy(body).into_owned());
    let kind = error.get("type").and_then(Value::as_str).unwrap_or("");
    match (status, kind) {
        (_, "exceed_context_size_error") => EngineError::ContextLengthExceeded(message),
        (400..=499, _) => EngineError::InvalidRequest {
            param: None,
            reason: InvalidReason::Other,
            message,
        },
        _ => EngineError::EngineFailure(message),
    }
}

/// The prompt's progress as llama-server reports it.
#[derive(Debug, Clone, Copy, PartialEq)]
struct Prefill {
    total: u32,
    cached: u32,
    processed: u32,
    elapsed_ms: f64,
}

struct Reply<'a> {
    sink: &'a mut EventSink,
    abort: &'a AbortSignal,
    cancel: CancelFlag,
    prefill: Option<Prefill>,
    prefilled: bool,
}

impl Reply<'_> {
    fn stream(&mut self, mut chunks: Box<dyn ResponseChunks>) -> Result<(), EngineError> {
        let mut pending = String::new();
        loop {
            let chunk = match chunks.next_chunk() {
                Ok(Some(chunk)) => chunk,
                Ok(None) => break,
                Err(failure) => return Err(self.unless_aborted(failure)),
            };
            pending.push_str(&String::from_utf8_lossy(&chunk));
            while let Some(end) = pending.find("\n\n") {
                let event: String = pending.drain(..end + 2).collect();
                if self.take_event(&event)? {
                    return Ok(());
                }
            }
        }
        if !pending.trim().is_empty() && self.take_event(&pending)? {
            return Ok(());
        }
        Err(self.unless_aborted(EngineError::EngineFailure(format!(
            "{READING_FAILED}the stream ended without a finish reason"
        ))))
    }

    /// One server-sent event; true once the reply is done.
    fn take_event(&mut self, event: &str) -> Result<bool, EngineError> {
        for line in event.lines() {
            let Some(data) = line.strip_prefix("data:") else {
                continue; // ":" pings and other fields
            };
            let data = data.trim();
            if data == "[DONE]" {
                continue;
            }
            let chunk: Value = serde_json::from_str(data)
                .map_err(|error| EngineError::EngineFailure(format!("{READING_FAILED}{error}")))?;
            if let Some(error) = chunk.get("error") {
                let code = error.get("code").and_then(Value::as_u64).unwrap_or(500);
                let body = json!({ "error": error }).to_string();
                return Err(self.unless_aborted(failure_of(
                    u16::try_from(code).unwrap_or(500),
                    body.as_bytes(),
                )));
            }
            if self.take_chunk(&chunk)? {
                return Ok(true);
            }
        }
        Ok(false)
    }

    fn take_chunk(&mut self, chunk: &Value) -> Result<bool, EngineError> {
        if let Some(progress) = chunk.get("prompt_progress") {
            let prefill = Prefill {
                total: count(progress.get("total")),
                cached: count(progress.get("cache")),
                processed: count(progress.get("processed")),
                elapsed_ms: progress
                    .get("time_ms")
                    .and_then(Value::as_f64)
                    .unwrap_or(0.0),
            };
            self.prefill = Some(prefill);
            self.emit(EngineEvent::PrefillProgress {
                processed: prefill.processed,
                cached: prefill.cached,
                total: prefill.total,
                elapsed_ms: prefill.elapsed_ms,
            })?;
        }
        let choice = chunk
            .get("choices")
            .and_then(Value::as_array)
            .and_then(|choices| choices.first());
        let Some(choice) = choice else {
            return Ok(false);
        };
        if let Some(delta) = choice.get("delta") {
            if let Some(reasoning) = delta.get("reasoning_content").and_then(Value::as_str)
                && !reasoning.is_empty()
            {
                self.ensure_prefilled(None)?;
                self.emit(EngineEvent::Reasoning(reasoning.to_owned()))?;
            }
            if let Some(content) = delta.get("content").and_then(Value::as_str)
                && !content.is_empty()
            {
                self.ensure_prefilled(None)?;
                self.emit(EngineEvent::Text(content.to_owned()))?;
            }
        }
        let Some(reason) = choice.get("finish_reason").and_then(Value::as_str) else {
            return Ok(false);
        };
        let timings = chunk.get("timings").cloned().unwrap_or(Value::Null);
        self.ensure_prefilled(Some(&timings))?;
        let proposed = count(timings.get("draft_n"));
        if proposed > 0 {
            self.emit(EngineEvent::Drafted {
                proposed,
                accepted: count(timings.get("draft_n_accepted")),
            })?;
        }
        self.emit(EngineEvent::Done {
            reason: match reason {
                "length" => FinishReason::Length,
                _ => FinishReason::Stop,
            },
            prompt_tokens: prompt_tokens(&timings)
                .unwrap_or_else(|| self.prefill.map_or(0, |p| p.total)),
            completion_tokens: count(timings.get("predicted_n")),
            prompt_ms: timings
                .get("prompt_ms")
                .and_then(Value::as_f64)
                .unwrap_or(0.0),
            gen_ms: timings
                .get("predicted_ms")
                .and_then(Value::as_f64)
                .unwrap_or(0.0),
        })?;
        Ok(true)
    }

    /// `Prefilled` once, before the first text: the prompt's size and the prefill's time, from the
    /// last progress report or, at the end, from the reply's timings.
    fn ensure_prefilled(&mut self, timings: Option<&Value>) -> Result<(), EngineError> {
        if self.prefilled {
            return Ok(());
        }
        self.prefilled = true;
        let from_timings = timings.and_then(|timings| {
            Some((
                prompt_tokens(timings)?,
                timings.get("prompt_ms").and_then(Value::as_f64)?,
            ))
        });
        let (prompt_tokens, prompt_ms) = match (self.prefill, from_timings) {
            (Some(prefill), _) => (prefill.total, prefill.elapsed_ms),
            (None, Some(timed)) => timed,
            (None, None) => (0, 0.0),
        };
        self.emit(EngineEvent::Prefilled {
            prompt_tokens,
            prompt_ms,
        })
    }

    /// A consumer that went away is an abort (arch 2.3.3).
    fn emit(&mut self, event: EngineEvent) -> Result<(), EngineError> {
        self.sink.emit(event).map_err(|_closed| {
            self.cancel.cancel();
            EngineError::reply_cancelled()
        })
    }

    /// A request that ended because it was cancelled fails as the cancel it is.
    fn unless_aborted(&self, failure: EngineError) -> EngineError {
        if self.abort.is_aborted() || self.cancel.is_cancelled() {
            return EngineError::reply_cancelled();
        }
        failure
    }
}

/// The whole prompt: the tokens read now and those reused from the cache.
fn prompt_tokens(timings: &Value) -> Option<u32> {
    let read = timings.get("prompt_n")?.as_u64()?;
    let reused = timings.get("cache_n").and_then(Value::as_u64).unwrap_or(0);
    u32::try_from(read + reused).ok()
}

fn count(value: Option<&Value>) -> u32 {
    value
        .and_then(Value::as_u64)
        .and_then(|n| u32::try_from(n).ok())
        .unwrap_or(0)
}

#[cfg(test)]
mod tests {
    use std::collections::BTreeMap;

    use turbollm_engine::{ChatMessage, GenerationParams, MessageContent, Role};

    use super::*;

    fn request(params: GenerationParams) -> GenerateRequest {
        GenerateRequest {
            messages: vec![ChatMessage {
                role: Role::User,
                content: MessageContent::Text("Hi".to_owned()),
            }],
            params,
        }
    }

    #[test]
    fn only_the_sampling_settings_given_are_sent() {
        let body = chat_request(&request(GenerationParams::default()));
        assert_eq!(body["stream"], true);
        assert_eq!(body["return_progress"], true);
        for unset in ["temperature", "top_p", "top_k", "seed", "max_tokens"] {
            assert!(body.get(unset).is_none(), "{unset} was sent");
        }
        assert_eq!(
            body["chat_template_kwargs"],
            json!({ "enable_thinking": false })
        );
        assert_eq!(
            body["messages"],
            json!([{ "role": "user", "content": "Hi" }])
        );
    }

    #[test]
    fn sampling_settings_and_template_kwargs_travel_as_json() {
        let mut kwargs = BTreeMap::new();
        kwargs.insert("reasoning_effort".to_owned(), "\"low\"".to_owned());
        kwargs.insert("raw".to_owned(), "not json".to_owned());
        let body = chat_request(&request(GenerationParams {
            max_tokens: Some(7),
            temperature: Some(0.0),
            top_p: Some(0.5),
            top_k: Some(3),
            seed: Some(42),
            enable_thinking: true,
            template_kwargs: kwargs,
        }));
        assert_eq!(body["max_tokens"], 7);
        assert_eq!(body["temperature"], 0.0);
        assert_eq!(body["top_k"], 3);
        assert_eq!(body["seed"], 42);
        assert_eq!(
            body["chat_template_kwargs"],
            json!({ "enable_thinking": true, "reasoning_effort": "low", "raw": "not json" })
        );
    }

    #[test]
    fn a_context_overflow_reads_as_one() {
        let body =
            br#"{"error":{"code":400,"message":"too long","type":"exceed_context_size_error"}}"#;
        assert_eq!(
            failure_of(400, body),
            EngineError::ContextLengthExceeded("too long".to_owned())
        );
        let body = br#"{"error":{"code":400,"message":"bad","type":"invalid_request_error"}}"#;
        assert!(matches!(
            failure_of(400, body),
            EngineError::InvalidRequest { .. }
        ));
        assert_eq!(
            failure_of(500, b"boom"),
            EngineError::EngineFailure("boom".to_owned())
        );
    }

    #[test]
    fn prompt_tokens_count_the_reused_prefix_too() {
        assert_eq!(
            prompt_tokens(&json!({ "prompt_n": 5, "cache_n": 10 })),
            Some(15)
        );
        assert_eq!(prompt_tokens(&json!({ "prompt_n": 5 })), Some(5));
        assert_eq!(prompt_tokens(&json!({})), None);
    }
}
