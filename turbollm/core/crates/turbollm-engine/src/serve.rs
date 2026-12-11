//! A model that answers HTTP requests itself: the in-app llama.cpp engine runs llama-server's own
//! engine, and every llama-server API path reaches its handlers through `ModelServer::serve`, bytes
//! in and bytes out, with no re-encoding (the SDK's server passes them through).

use std::sync::Arc;
use std::sync::atomic::{AtomicBool, Ordering};

use crate::engine::BoxFuture;
use crate::error::EngineError;

/// One request for a model's own server.
#[derive(Debug, Clone, Default, PartialEq, Eq)]
pub struct ServeRequest {
    /// "GET", "POST" or "DELETE".
    pub method: String,
    /// "/v1/chat/completions".
    pub path: String,
    /// After the '?', as sent (percent-encoded).
    pub query: Option<String>,
    pub headers: Vec<(String, String)>,
    pub body: Vec<u8>,
    /// A multipart request's files; its text fields travel in `body` as a JSON object.
    pub files: Vec<UploadedFile>,
}

#[derive(Debug, Clone, Default, PartialEq, Eq)]
pub struct UploadedFile {
    pub field: String,
    pub filename: String,
    pub content_type: String,
    pub data: Vec<u8>,
}

/// A stream's chunks, read one at a time. Reads block, so they run off the async runtime.
pub trait ResponseChunks: Send {
    /// The next chunk, `None` once the stream ended. A failure ends the stream.
    fn next_chunk(&mut self) -> Result<Option<Vec<u8>>, EngineError>;
}

pub enum ServedBody {
    Full(Vec<u8>),
    Stream(Box<dyn ResponseChunks>),
}

impl std::fmt::Debug for ServedBody {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        match self {
            ServedBody::Full(bytes) => write!(f, "Full({} bytes)", bytes.len()),
            ServedBody::Stream(_) => f.write_str("Stream"),
        }
    }
}

/// The answer to a `ServeRequest`. Dropping it ends the request; `cancel` stops it from any thread.
#[derive(Debug)]
pub struct ServedResponse {
    pub status: u16,
    pub content_type: String,
    pub headers: Vec<(String, String)>,
    pub body: ServedBody,
    pub cancel: CancelFlag,
}

/// Set once the client is gone or the request was cancelled; the server polls it.
#[derive(Debug, Clone, Default)]
pub struct CancelFlag(Arc<AtomicBool>);

impl CancelFlag {
    pub fn new() -> CancelFlag {
        CancelFlag::default()
    }

    pub fn cancel(&self) {
        self.0.store(true, Ordering::SeqCst);
    }

    pub fn is_cancelled(&self) -> bool {
        self.0.load(Ordering::SeqCst)
    }

    /// The flag itself, for a native callback that reads it.
    pub fn shared(&self) -> Arc<AtomicBool> {
        Arc::clone(&self.0)
    }
}

/// One WebSocket message.
#[derive(Debug, Clone, PartialEq, Eq)]
pub enum SocketMessage {
    Text(Vec<u8>),
    Binary(Vec<u8>),
}

/// A WebSocket session with the model's server (llama-server's `/v1/realtime`), whose handler runs
/// until the session ends. Thread-safe: one thread may wait in `next` while others send. Dropping
/// it ends the session.
pub trait ServedSocket: Send + Sync {
    /// A client message for the server; false once the session ended.
    fn send(&self, message: SocketMessage) -> bool;
    /// The server's next message, `None` once the session ended. Blocks, so it runs off the async
    /// runtime.
    fn next(&self) -> Option<SocketMessage>;
    /// The client is gone: the server stops reading and waiting, and `next` ends.
    fn close_input(&self);
}

/// The server of a loaded model; thread-safe. `serve` registers the request at once and returns
/// the future of its answer, which resolves when the handler answered (for a stream: once its
/// first chunk is ready). Dropping the future before then cancels the request.
pub trait ModelServer: Send + Sync {
    fn serve(
        &self,
        request: ServeRequest,
        cancel: CancelFlag,
    ) -> Result<BoxFuture<Result<ServedResponse, EngineError>>, EngineError>;

    /// A WebSocket session with the server's handler for the request's path; only its path, query
    /// and headers are read. A server with no socket refuses.
    fn open_socket(&self, request: ServeRequest) -> Result<Box<dyn ServedSocket>, EngineError> {
        let _ = request;
        Err(EngineError::EngineFailure(
            crate::engine::NOT_SERVED.to_owned(),
        ))
    }
}
