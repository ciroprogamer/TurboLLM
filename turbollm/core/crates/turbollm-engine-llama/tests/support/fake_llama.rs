//! A scripted engine library (C ABI 5): llama-server's engine as the Rust side sees it. It records
//! every open and request with the thread that made it, answers a few llama-server paths from a
//! script, polls a request's stop callback the way llama-server's handlers do, and counts the
//! servers and responses still alive, so a test can tell a leak or a use after free.

use std::collections::VecDeque;
use std::ffi::c_void;
use std::path::PathBuf;
use std::ptr::NonNull;
use std::sync::{Arc, Mutex, MutexGuard, PoisonError};
use std::time::{Duration, Instant};

use serde_json::{Value, json};
use turbollm_engine::EngineError;
use turbollm_engine_llama::LoadedLibrary;
use turbollm_engine_llama::api::{
    CHUNK_LAST, CHUNK_MORE, Chunk, Head, LlamaCalls, OpenRequest, Placement, RawRequest, Response,
    Server, StopFn, TL_MODE_CPU,
};

pub const FAKE_LIBRARY_FILE: &str = "fake/turbollm_core_llama_base";
/// The longest a request waits for its stop callback before the fake gives up on the test.
const STOP_LIMIT: Duration = Duration::from_secs(30);
const STOP_POLL: Duration = Duration::from_millis(1);

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct Opened {
    pub model_path: String,
    pub args: Vec<String>,
    pub placement: Placement,
    pub log_path: Option<String>,
    pub thread: String,
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct Seen {
    pub method: String,
    pub path: String,
    pub query: Option<String>,
    pub headers: Option<String>,
    pub body: Vec<u8>,
    pub files: Vec<(String, String, String, Vec<u8>)>,
    pub thread: String,
}

impl Seen {
    pub fn json(&self) -> Value {
        serde_json::from_slice(&self.body).expect("the request body is JSON")
    }
}

/// What the test scripts before a call.
pub struct Script {
    pub library_failure: Option<EngineError>,
    pub open_failure: Option<String>,
    pub load_progress: Vec<f32>,
    /// The `TL_MODE_*` the server reports it runs in.
    pub mode: i32,
    pub notes: String,
    pub n_ctx: u32,
    pub n_ctx_train: u32,
    /// The chat completion's status; another than 200 answers `chat_error` in full.
    pub chat_status: u16,
    pub chat_error: Value,
    /// The chat completion stream's events, each sent as one `data:` line.
    pub chat_events: Vec<Value>,
    /// The stream sends its events but its finish, then waits for the request's stop callback
    /// instead of ending.
    pub chat_hangs: bool,
    /// Panics inside the next request call, as a native bug would surface through Rust.
    pub panic_in_request: Option<&'static str>,
}

impl Default for Script {
    fn default() -> Self {
        Script {
            library_failure: None,
            open_failure: None,
            load_progress: Vec::new(),
            mode: TL_MODE_CPU,
            notes: "No GPU llama.cpp can use was found; running on the CPU.\n".to_owned(),
            n_ctx: 4096,
            n_ctx_train: 32768,
            chat_status: 200,
            chat_error: Value::Null,
            chat_events: reply_events(),
            chat_hangs: false,
            panic_in_request: None,
        }
    }
}

/// A reply as llama-server streams it: progress, reasoning, text, then the finish with timings.
pub fn reply_events() -> Vec<Value> {
    vec![
        json!({"choices": [], "prompt_progress": {"total": 12, "cache": 2, "processed": 6, "time_ms": 3.0}}),
        json!({"choices": [], "prompt_progress": {"total": 12, "cache": 2, "processed": 12, "time_ms": 5.5}}),
        json!({"choices": [{"index": 0, "delta": {"role": "assistant", "content": null}}]}),
        json!({"choices": [{"index": 0, "delta": {"reasoning_content": "Thinking."}}]}),
        json!({"choices": [{"index": 0, "delta": {"content": "Hel"}}]}),
        json!({"choices": [{"index": 0, "delta": {"content": "lo."}}]}),
        json!({
            "choices": [{"index": 0, "delta": {}, "finish_reason": "stop"}],
            "timings": {"cache_n": 2, "prompt_n": 10, "prompt_ms": 5.5, "predicted_n": 3, "predicted_ms": 30.0}
        }),
    ]
}

#[derive(Default)]
pub struct Record {
    pub library_opens: u32,
    pub backend_inits: u32,
    pub opens: Vec<Opened>,
    pub requests: Vec<Seen>,
    pub closes: Vec<String>,
    pub live_servers: i32,
    pub live_responses: i32,
    /// A server closed while one of its responses was alive: a use after free in the real library.
    pub closed_under_a_response: bool,
}

pub struct FakeLlama {
    script: Mutex<Script>,
    record: Mutex<Record>,
}

impl FakeLlama {
    pub fn new() -> Arc<FakeLlama> {
        FakeLlama::scripted(Script::default())
    }

    pub fn scripted(script: Script) -> Arc<FakeLlama> {
        Arc::new(FakeLlama {
            script: Mutex::new(script),
            record: Mutex::new(Record::default()),
        })
    }

    pub fn script(&self) -> MutexGuard<'_, Script> {
        self.script.lock().unwrap_or_else(PoisonError::into_inner)
    }

    pub fn record(&self) -> MutexGuard<'_, Record> {
        self.record.lock().unwrap_or_else(PoisonError::into_inner)
    }

    /// The library as the backend's opener returns it.
    pub fn library(self: &Arc<Self>) -> Result<LoadedLibrary, EngineError> {
        self.record().library_opens += 1;
        if let Some(failure) = self.script().library_failure.clone() {
            return Err(failure);
        }
        Ok(LoadedLibrary {
            calls: Arc::new(FakeCalls(Arc::clone(self))),
            file: PathBuf::from(FAKE_LIBRARY_FILE),
        })
    }

    pub fn last_open(&self) -> Opened {
        self.record()
            .opens
            .last()
            .cloned()
            .expect("a server was opened")
    }

    /// The requests to `path`, in order.
    pub fn requests_to(&self, path: &str) -> Vec<Seen> {
        self.record()
            .requests
            .iter()
            .filter(|seen| seen.path == path)
            .cloned()
            .collect()
    }

    pub fn live(&self) -> (i32, i32) {
        let record = self.record();
        (record.live_servers, record.live_responses)
    }
}

struct FakeCalls(Arc<FakeLlama>);

/// One response the fake handed out, freed by `response_free`.
struct FakeResponse {
    head: Head,
    body: Vec<u8>,
    chunks: VecDeque<Vec<u8>>,
    hangs: bool,
    stop: Option<(StopFn, usize)>,
}

impl FakeResponse {
    fn full(status: u16, body: &Value) -> FakeResponse {
        FakeResponse {
            head: Head {
                status,
                content_type: "application/json; charset=utf-8".to_owned(),
                headers: Vec::new(),
                is_stream: false,
            },
            body: body.to_string().into_bytes(),
            chunks: VecDeque::new(),
            hangs: false,
            stop: None,
        }
    }

    fn stopped(&self) -> bool {
        self.stop.is_some_and(|(stop, data)| {
            // SAFETY: the caller keeps the stop data alive until it frees this response.
            unsafe { stop(data as *mut c_void) }
        })
    }

    /// Polls the stop callback like llama-server's handlers do, until it says stop.
    fn wait_for_stop(&self) {
        let deadline = Instant::now() + STOP_LIMIT;
        while !self.stopped() {
            assert!(Instant::now() < deadline, "the request was never stopped");
            std::thread::sleep(STOP_POLL);
        }
    }
}

fn thread_name() -> String {
    std::thread::current()
        .name()
        .unwrap_or("unnamed")
        .to_owned()
}

fn text(c: Option<&std::ffi::CStr>) -> Option<String> {
    c.map(|c| c.to_string_lossy().into_owned())
}

impl LlamaCalls for FakeCalls {
    fn backend_init(&self) {
        self.0.record().backend_inits += 1;
    }

    unsafe fn server_open(&self, request: &OpenRequest<'_>) -> Result<Server, String> {
        let (progress, failure) = {
            let script = self.0.script();
            (script.load_progress.clone(), script.open_failure.clone())
        };
        self.0.record().opens.push(Opened {
            model_path: request.model_path.to_string_lossy().into_owned(),
            args: request
                .args
                .iter()
                .map(|arg| arg.to_string_lossy().into_owned())
                .collect(),
            placement: request.placement,
            log_path: text(request.log_path),
            thread: thread_name(),
        });
        if let Some(report) = request.progress {
            for value in progress {
                // SAFETY: the caller passed the data its callback reads.
                unsafe { report(value, request.progress_data) };
            }
        }
        if let Some(failure) = failure {
            return Err(failure);
        }
        self.0.record().live_servers += 1;
        let handle = NonNull::from(Box::leak(Box::new(0u8))).cast::<c_void>();
        // SAFETY: this fake made the handle and frees it only in `server_close`.
        Ok(unsafe { Server::from_raw(handle) })
    }

    fn server_notes(&self, _server: &Server) -> String {
        self.0.script().notes.clone()
    }

    fn server_mode(&self, _server: &Server) -> i32 {
        self.0.script().mode
    }

    unsafe fn server_request(
        &self,
        _server: &Server,
        request: &RawRequest<'_>,
    ) -> Option<Response> {
        let seen = Seen {
            method: request.method.to_string_lossy().into_owned(),
            path: request.path.to_string_lossy().into_owned(),
            query: text(request.query),
            headers: text(request.headers),
            body: request.body.to_vec(),
            files: request
                .files
                .iter()
                .map(|file| {
                    (
                        file.field.to_string_lossy().into_owned(),
                        file.filename.to_string_lossy().into_owned(),
                        file.content_type.to_string_lossy().into_owned(),
                        file.data.to_vec(),
                    )
                })
                .collect(),
            thread: thread_name(),
        };
        self.0.record().requests.push(seen.clone());
        if let Some(message) = self.0.script().panic_in_request.take() {
            panic!("{message}");
        }
        let stop = request
            .should_stop
            .map(|stop| (stop, request.stop_data as usize));
        let mut response = self.answer(&seen);
        response.stop = stop;
        if seen.path == "/hang" {
            // A handler that answers only once the client goes away, as a non-streamed reply does.
            response.wait_for_stop();
        }
        self.0.record().live_responses += 1;
        let handle = NonNull::from(Box::leak(Box::new(response))).cast::<c_void>();
        // SAFETY: this fake made the handle and frees it only in `response_free`.
        Some(unsafe { Response::from_raw(handle) })
    }

    fn response_head(&self, response: &Response) -> Head {
        fake(response).head.clone()
    }

    fn response_body(&self, response: &Response) -> Vec<u8> {
        fake(response).body.clone()
    }

    fn response_next(&self, response: &mut Response) -> Chunk {
        // SAFETY: a live response of this fake; `&mut` keeps it to one caller.
        let response = unsafe { &mut *response.as_ptr().cast::<FakeResponse>() };
        if response.stopped() {
            return Chunk {
                status: CHUNK_LAST,
                bytes: Vec::new(),
            };
        }
        if let Some(bytes) = response.chunks.pop_front() {
            return Chunk {
                status: CHUNK_MORE,
                bytes,
            };
        }
        if response.hangs {
            response.wait_for_stop();
        }
        Chunk {
            status: CHUNK_LAST,
            bytes: Vec::new(),
        }
    }

    fn response_free(&self, response: Response) {
        // SAFETY: made by `server_request` with `Box::leak`, freed once.
        drop(unsafe { Box::from_raw(response.as_ptr().cast::<FakeResponse>()) });
        self.0.record().live_responses -= 1;
    }

    fn server_close(&self, server: Server) {
        // SAFETY: made by `server_open` with `Box::leak`, closed once.
        drop(unsafe { Box::from_raw(server.as_ptr().cast::<u8>()) });
        let mut record = self.0.record();
        record.live_servers -= 1;
        record.closed_under_a_response |= record.live_responses > 0;
        record.closes.push(thread_name());
    }
}

impl FakeCalls {
    fn answer(&self, seen: &Seen) -> FakeResponse {
        let script = self.0.script();
        match (seen.method.as_str(), seen.path.as_str()) {
            ("GET", "/v1/models") => FakeResponse::full(
                200,
                &json!({"object": "list", "data": [{"id": "fake", "meta": {
                    "n_ctx": script.n_ctx, "n_ctx_train": script.n_ctx_train,
                }}]}),
            ),
            ("POST", "/v1/chat/completions") if script.chat_status != 200 => {
                FakeResponse::full(script.chat_status, &script.chat_error)
            }
            ("POST", "/v1/chat/completions") => {
                // A held reply is still going: it never sends its finish, which would let a
                // reader see it end before a cancel reaches it.
                let mut chunks: VecDeque<Vec<u8>> = script
                    .chat_events
                    .iter()
                    .filter(|event| !(script.chat_hangs && finishes(event)))
                    .map(|event| format!("data: {event}\n\n").into_bytes())
                    .collect();
                if !script.chat_hangs {
                    chunks.push_back(b"data: [DONE]\n\n".to_vec());
                }
                FakeResponse {
                    head: Head {
                        status: 200,
                        content_type: "text/event-stream".to_owned(),
                        headers: vec![("Cache-Control".to_owned(), "no-cache".to_owned())],
                        is_stream: true,
                    },
                    body: Vec::new(),
                    chunks,
                    hangs: script.chat_hangs,
                    stop: None,
                }
            }
            ("POST", "/tokenize") => {
                let mut response = FakeResponse::full(200, &json!({"tokens": [1, 2, 3]}));
                response
                    .head
                    .headers
                    .push(("X-Fake".to_owned(), "yes".to_owned()));
                response
            }
            ("POST", "/hang") => FakeResponse::full(200, &Value::Null),
            _ => FakeResponse::full(
                404,
                &json!({"error": {"code": 404, "message": "Not Found", "type": "not_found_error"}}),
            ),
        }
    }
}

/// A stream event that ends the reply: a choice with a finish reason.
fn finishes(event: &Value) -> bool {
    event["choices"].as_array().is_some_and(|choices| {
        choices
            .iter()
            .any(|choice| !choice["finish_reason"].is_null())
    })
}

fn fake(response: &Response) -> &FakeResponse {
    // SAFETY: a live response of this fake.
    unsafe { &*response.as_ptr().cast::<FakeResponse>() }
}
