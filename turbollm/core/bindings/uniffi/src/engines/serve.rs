//! A request for the loaded model's own server (the in-app llama.cpp engine runs llama-server's
//! engine), bytes in and bytes out. Kotlin pulls a streamed body chunk by chunk (arch 8: pull, never
//! push); a read blocks on a thread of the core's runtime, never on the caller's. `cancel`, a dropped
//! `serve` future or a dropped response stops the request in llama-server.

use std::sync::{Arc, Mutex, PoisonError};

use turbollm_core::engines::Engines;
use turbollm_engine::{
    CancelFlag, EngineError, ResponseChunks, ServeRequest, ServedBody, ServedResponse,
    ServedSocket, SocketMessage, UploadedFile,
};

use crate::engines::engines::on_core;
use crate::engines::failure::CoreEngineException;

#[derive(Debug, Clone, PartialEq, Eq, uniffi::Record)]
pub struct CoreHeader {
    pub name: String,
    pub value: String,
}

#[derive(Debug, Clone, PartialEq, Eq, uniffi::Record)]
pub struct CoreUploadedFile {
    pub field: String,
    pub filename: String,
    pub content_type: String,
    pub data: Vec<u8>,
}

#[derive(Debug, Clone, PartialEq, Eq, uniffi::Record)]
pub struct CoreServeRequest {
    /// "GET", "POST" or "DELETE".
    pub method: String,
    /// "/v1/chat/completions".
    pub path: String,
    /// After the '?', as sent.
    #[uniffi(default = None)]
    pub query: Option<String>,
    #[uniffi(default = [])]
    pub headers: Vec<CoreHeader>,
    /// No default: UniFFI's Kotlin has none for bytes.
    pub body: Vec<u8>,
    /// A multipart request's files; its text fields travel in `body` as a JSON object.
    #[uniffi(default = [])]
    pub files: Vec<CoreUploadedFile>,
}

impl From<CoreServeRequest> for ServeRequest {
    fn from(request: CoreServeRequest) -> ServeRequest {
        ServeRequest {
            method: request.method,
            path: request.path,
            query: request.query,
            headers: request
                .headers
                .into_iter()
                .map(|header| (header.name, header.value))
                .collect(),
            body: request.body,
            files: request
                .files
                .into_iter()
                .map(|file| UploadedFile {
                    field: file.field,
                    filename: file.filename,
                    content_type: file.content_type,
                    data: file.data,
                })
                .collect(),
        }
    }
}

type SharedChunks = Arc<Mutex<Option<Box<dyn ResponseChunks>>>>;

/// llama-server's answer: its status and headers, then a full body or a stream of chunks.
#[derive(uniffi::Object)]
pub struct CoreServedResponse {
    engines: Arc<Engines>,
    status: u16,
    content_type: String,
    headers: Vec<CoreHeader>,
    body: Vec<u8>,
    chunks: Option<SharedChunks>,
    cancel: CancelFlag,
}

#[uniffi::export]
impl CoreServedResponse {
    pub fn status(&self) -> u16 {
        self.status
    }

    pub fn content_type(&self) -> String {
        self.content_type.clone()
    }

    pub fn headers(&self) -> Vec<CoreHeader> {
        self.headers.clone()
    }

    /// True when the body comes from `next_chunk`, as llama-server's streams (server-sent events) do.
    pub fn is_stream(&self) -> bool {
        self.chunks.is_some()
    }

    /// The whole body of a response that is not a stream; empty for a stream.
    pub fn body(&self) -> Vec<u8> {
        self.body.clone()
    }

    /// The stream's next chunk, as llama-server wrote it; `None` once it ended, and at once for a
    /// response that is not a stream.
    pub async fn next_chunk(&self) -> Result<Option<Vec<u8>>, CoreEngineException> {
        let Some(chunks) = self.chunks.clone() else {
            return Ok(None);
        };
        on_core(&self.engines, async move {
            tokio::task::spawn_blocking(move || read_chunk(&chunks))
                .await
                .unwrap_or_else(|stopped| Err(EngineError::EngineFailure(stopped.to_string())))
        })
        .await
    }

    /// Stops the request in llama-server; idempotent, from any thread.
    pub fn cancel(&self) {
        self.cancel.cancel();
    }
}

impl Drop for CoreServedResponse {
    /// A response nobody reads any more stops its request; its native response is freed once a
    /// read still running returns.
    fn drop(&mut self) {
        self.cancel.cancel();
    }
}

fn read_chunk(chunks: &SharedChunks) -> Result<Option<Vec<u8>>, EngineError> {
    let mut chunks = chunks.lock().unwrap_or_else(PoisonError::into_inner);
    let Some(reader) = chunks.as_mut() else {
        return Ok(None);
    };
    let chunk = reader.next_chunk();
    if !matches!(chunk, Ok(Some(_))) {
        // Ended or failed: free the native response now rather than when Kotlin lets go.
        *chunks = None;
    }
    chunk
}

impl CoreServedResponse {
    pub(crate) fn new(engines: Arc<Engines>, response: ServedResponse) -> CoreServedResponse {
        let (body, chunks) = match response.body {
            ServedBody::Full(body) => (body, None),
            ServedBody::Stream(chunks) => (Vec::new(), Some(Arc::new(Mutex::new(Some(chunks))))),
        };
        CoreServedResponse {
            engines,
            status: response.status,
            content_type: response.content_type,
            headers: response
                .headers
                .into_iter()
                .map(|(name, value)| CoreHeader { name, value })
                .collect(),
            body,
            chunks,
            cancel: response.cancel,
        }
    }
}

/// One WebSocket message: text as sent (UTF-8), or bytes.
#[derive(Debug, Clone, PartialEq, Eq, uniffi::Enum)]
pub enum CoreSocketMessage {
    Text { text: String },
    Binary { data: Vec<u8> },
}

impl From<CoreSocketMessage> for SocketMessage {
    fn from(message: CoreSocketMessage) -> SocketMessage {
        match message {
            CoreSocketMessage::Text { text } => SocketMessage::Text(text.into_bytes()),
            CoreSocketMessage::Binary { data } => SocketMessage::Binary(data),
        }
    }
}

impl From<SocketMessage> for CoreSocketMessage {
    fn from(message: SocketMessage) -> CoreSocketMessage {
        match message {
            SocketMessage::Text(bytes) => CoreSocketMessage::Text {
                text: String::from_utf8(bytes)
                    .unwrap_or_else(|bytes| String::from_utf8_lossy(bytes.as_bytes()).into_owned()),
            },
            SocketMessage::Binary(data) => CoreSocketMessage::Binary { data },
        }
    }
}

/// A WebSocket session with the loaded model's own server (llama-server's `/v1/realtime`): its
/// handler runs until the session ends. Kotlin pulls the server's messages (`next`, which waits on a
/// thread of the core's runtime) and sends the client's; `close`, an unload or dropping it ends the
/// session.
#[derive(uniffi::Object)]
pub struct CoreServedSocket {
    engines: Arc<Engines>,
    socket: Arc<dyn ServedSocket>,
}

#[uniffi::export]
impl CoreServedSocket {
    /// A client message for the server; false once the session ended. Does not wait.
    pub fn send(&self, message: CoreSocketMessage) -> bool {
        self.socket.send(message.into())
    }

    /// The server's next message, `None` once the session ended.
    pub async fn next(&self) -> Option<CoreSocketMessage> {
        let socket = Arc::clone(&self.socket);
        on_core(&self.engines, async move {
            Ok::<_, EngineError>(
                tokio::task::spawn_blocking(move || socket.next().map(CoreSocketMessage::from))
                    .await
                    .unwrap_or(None),
            )
        })
        .await
        .unwrap_or(None)
    }

    /// The client is gone: the server stops reading and waiting, and `next` ends. Idempotent, from
    /// any thread. (Kotlin's own `close` frees the object.)
    pub fn close_input(&self) {
        self.socket.close_input();
    }
}

impl Drop for CoreServedSocket {
    /// The session's native state is freed once a read still running returns.
    fn drop(&mut self) {
        self.socket.close_input();
    }
}

impl CoreServedSocket {
    pub(crate) fn new(engines: Arc<Engines>, socket: Box<dyn ServedSocket>) -> CoreServedSocket {
        CoreServedSocket {
            engines,
            socket: Arc::from(socket),
        }
    }
}
