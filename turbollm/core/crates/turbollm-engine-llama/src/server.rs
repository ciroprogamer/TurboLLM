//! llama-server's engine running in this process for one open model: requests reach its handlers
//! through the library, from any thread, and the server answers them with its own slots and queue.
//! Closing it cancels the requests still running, waits for their native calls, frees their
//! responses, ends its WebSocket sessions, then frees the server, so no response or socket outlives
//! it whoever still holds one.

use std::ffi::{CString, c_void};
use std::sync::atomic::{AtomicBool, Ordering};
use std::sync::{Arc, Mutex, MutexGuard, PoisonError, RwLock, Weak};

use tokio::sync::oneshot;
use turbollm_engine::{
    BoxFuture, CancelFlag, EngineError, MODEL_UNLOADED, ModelServer, ResponseChunks, ServeRequest,
    ServedBody, ServedResponse, ServedSocket, SocketMessage,
};

use crate::SharedCalls;
use crate::api::{
    CHUNK_LAST, CHUNK_MORE, RawFile, RawRequest, Response, SOCKET_BINARY, SOCKET_TEXT, Server,
    Socket,
};

const SERVE_THREAD_NAME: &str = "turbollm-llama-serve";
const NO_RESPONSE: &str = "llama.cpp gave no response (out of memory).";
const STREAM_FAILED: &str = "llama.cpp failed while streaming the response: ";

/// One request's response, and the flag its native stop callback reads. The flag lives as long
/// as the response, which the library reads it through until the response is freed.
struct Slot {
    cancel: CancelFlag,
    stop: Arc<AtomicBool>,
    native: Mutex<Option<Response>>,
}

impl Slot {
    fn new(cancel: CancelFlag) -> Slot {
        Slot {
            stop: cancel.shared(),
            cancel,
            native: Mutex::new(None),
        }
    }

    fn native(&self) -> MutexGuard<'_, Option<Response>> {
        self.native.lock().unwrap_or_else(PoisonError::into_inner)
    }
}

/// The open server and the requests it is answering.
pub(crate) struct LlamaServer {
    calls: SharedCalls,
    /// Read while a request runs in the library; written by `close` alone, which then has every
    /// request call done and no new one starting.
    server: RwLock<Option<Server>>,
    registry: Mutex<Registry>,
}

#[derive(Default)]
struct Registry {
    closing: bool,
    slots: Vec<Weak<Slot>>,
    sockets: Vec<Weak<SocketSlot>>,
}

/// One WebSocket session. Its calls share the lock; freeing it takes it alone, once the client's
/// side is closed so a read in progress returns.
struct SocketSlot {
    native: RwLock<Option<Socket>>,
    /// One `next` at a time: the library's message stays valid only until the next read.
    reading: Mutex<()>,
}

impl SocketSlot {
    /// Closes the client's side, then frees the session once no call is in progress.
    fn end(&self, calls: &SharedCalls) {
        if let Some(socket) = self
            .native
            .read()
            .unwrap_or_else(PoisonError::into_inner)
            .as_ref()
        {
            calls.socket_close_input(socket);
        }
        let taken = self
            .native
            .write()
            .unwrap_or_else(PoisonError::into_inner)
            .take();
        if let Some(socket) = taken {
            calls.socket_free(socket);
        }
    }
}

impl LlamaServer {
    pub(crate) fn new(calls: SharedCalls, server: Server) -> Arc<LlamaServer> {
        Arc::new(LlamaServer {
            calls,
            server: RwLock::new(Some(server)),
            registry: Mutex::new(Registry::default()),
        })
    }

    /// Registers a request, unless the server is closing.
    fn register(&self, cancel: CancelFlag) -> Result<Arc<Slot>, EngineError> {
        let mut registry = self.registry();
        if registry.closing {
            return Err(EngineError::ModelNotLoaded(MODEL_UNLOADED.to_owned()));
        }
        registry.slots.retain(|slot| slot.strong_count() > 0);
        let slot = Arc::new(Slot::new(cancel));
        registry.slots.push(Arc::downgrade(&slot));
        Ok(slot)
    }

    /// Serves `request` on this thread, blocking until the handler answers.
    pub(crate) fn answer(
        self: &Arc<Self>,
        request: &ServeRequest,
        cancel: CancelFlag,
    ) -> Result<ServedResponse, EngineError> {
        let slot = self.register(cancel.clone())?;
        let head = self.start(request, &slot)?;
        let body = if head.is_stream {
            ServedBody::Stream(Box::new(Chunks {
                server: Arc::clone(self),
                slot,
                ended: false,
            }))
        } else {
            let mut native = slot.native();
            let body = native
                .as_ref()
                .map(|response| self.calls.response_body(response))
                .unwrap_or_default();
            if let Some(response) = native.take() {
                self.calls.response_free(response);
            }
            ServedBody::Full(body)
        };
        Ok(ServedResponse {
            status: head.status,
            content_type: head.content_type,
            headers: head.headers,
            body,
            cancel,
        })
    }

    /// Runs the handler and keeps its response in `slot`.
    fn start(
        &self,
        request: &ServeRequest,
        slot: &Arc<Slot>,
    ) -> Result<crate::api::Head, EngineError> {
        let strings = RequestStrings::of(request)?;
        let files: Vec<RawFile<'_>> = strings
            .files
            .iter()
            .zip(&request.files)
            .map(|((field, filename, content_type), file)| RawFile {
                field,
                filename,
                content_type,
                data: &file.data,
            })
            .collect();
        let raw = RawRequest {
            method: &strings.method,
            path: &strings.path,
            query: strings.query.as_deref(),
            headers: strings.headers.as_deref(),
            body: &request.body,
            files: &files,
            should_stop: Some(stop_requested),
            stop_data: Arc::as_ptr(&slot.stop).cast_mut().cast::<c_void>(),
        };
        let server = self.server.read().unwrap_or_else(PoisonError::into_inner);
        let Some(server) = server.as_ref() else {
            return Err(EngineError::ModelNotLoaded(MODEL_UNLOADED.to_owned()));
        };
        // SAFETY: the stop flag outlives the response: both live in `slot`, and the response is
        // freed before the slot (`Chunks`, `close`, or here when the body is read at once).
        let response = unsafe { self.calls.server_request(server, &raw) }
            .ok_or_else(|| EngineError::EngineFailure(NO_RESPONSE.to_owned()))?;
        let head = self.calls.response_head(&response);
        *slot.native() = Some(response);
        Ok(head)
    }

    /// Opens a WebSocket session with the handler for the request's path.
    fn open_socket(self: &Arc<Self>, request: &ServeRequest) -> Result<LlamaSocket, EngineError> {
        let mut registry = self.registry();
        if registry.closing {
            return Err(EngineError::ModelNotLoaded(MODEL_UNLOADED.to_owned()));
        }
        let strings = RequestStrings::of(request)?;
        let raw = RawRequest {
            method: &strings.method,
            path: &strings.path,
            query: strings.query.as_deref(),
            headers: strings.headers.as_deref(),
            body: &[],
            files: &[],
            should_stop: None,
            stop_data: std::ptr::null_mut(),
        };
        let server = self.server.read().unwrap_or_else(PoisonError::into_inner);
        let Some(server) = server.as_ref() else {
            return Err(EngineError::ModelNotLoaded(MODEL_UNLOADED.to_owned()));
        };
        // SAFETY: the request's strings live in `strings`, alive for the call.
        let socket = unsafe { self.calls.socket_open(server, &raw) }.map_err(|message| {
            EngineError::InvalidRequest {
                param: None,
                reason: turbollm_engine::InvalidReason::Other,
                message,
            }
        })?;
        let slot = Arc::new(SocketSlot {
            native: RwLock::new(Some(socket)),
            reading: Mutex::new(()),
        });
        registry.sockets.retain(|socket| socket.strong_count() > 0);
        registry.sockets.push(Arc::downgrade(&slot));
        Ok(LlamaSocket {
            server: Arc::clone(self),
            slot,
        })
    }

    /// Cancels every request, waits for their library calls, frees their responses, ends every
    /// WebSocket session, then frees the server. Blocking; later requests are refused as unloaded.
    pub(crate) fn close(&self) {
        let (slots, sockets): (Vec<Arc<Slot>>, Vec<Arc<SocketSlot>>) = {
            let mut registry = self.registry();
            registry.closing = true;
            let slots = registry
                .slots
                .drain(..)
                .filter_map(|slot| slot.upgrade())
                .collect();
            let sockets = registry
                .sockets
                .drain(..)
                .filter_map(|socket| socket.upgrade())
                .collect();
            (slots, sockets)
        };
        for slot in &slots {
            slot.cancel.cancel();
        }
        for socket in &sockets {
            socket.end(&self.calls);
        }
        let mut server = self.server.write().unwrap_or_else(PoisonError::into_inner);
        for slot in &slots {
            if let Some(response) = slot.native().take() {
                self.calls.response_free(response);
            }
        }
        if let Some(server) = server.take() {
            self.calls.server_close(server);
        }
    }

    fn registry(&self) -> MutexGuard<'_, Registry> {
        self.registry.lock().unwrap_or_else(PoisonError::into_inner)
    }
}

impl Drop for LlamaServer {
    fn drop(&mut self) {
        self.close();
    }
}

/// The server as the engine crate reaches it, from any thread.
pub(crate) struct SharedServer(pub(crate) Arc<LlamaServer>);

impl ModelServer for SharedServer {
    fn serve(
        &self,
        request: ServeRequest,
        cancel: CancelFlag,
    ) -> Result<BoxFuture<Result<ServedResponse, EngineError>>, EngineError> {
        if self.0.registry().closing {
            return Err(EngineError::ModelNotLoaded(MODEL_UNLOADED.to_owned()));
        }
        let (answered, answer) = oneshot::channel();
        let server = Arc::clone(&self.0);
        let thread_cancel = cancel.clone();
        std::thread::Builder::new()
            .name(SERVE_THREAD_NAME.to_owned())
            .spawn(move || {
                let _ = answered.send(server.answer(&request, thread_cancel));
            })
            .map_err(|error| {
                EngineError::EngineFailure(format!("A request thread could not start: {error}"))
            })?;
        let guard = CancelOnDrop(Some(cancel));
        Ok(Box::pin(async move {
            let answer = answer.await.unwrap_or_else(|_| {
                Err(EngineError::EngineFailure(
                    "The request thread stopped.".to_owned(),
                ))
            });
            guard.disarm();
            answer
        }))
    }

    fn open_socket(&self, request: ServeRequest) -> Result<Box<dyn ServedSocket>, EngineError> {
        Ok(Box::new(self.0.open_socket(&request)?))
    }
}

/// A WebSocket session with llama-server's handler, as the engine crate reaches it. Dropping it
/// ends the session.
pub(crate) struct LlamaSocket {
    server: Arc<LlamaServer>,
    slot: Arc<SocketSlot>,
}

impl ServedSocket for LlamaSocket {
    fn send(&self, message: SocketMessage) -> bool {
        let native = self
            .slot
            .native
            .read()
            .unwrap_or_else(PoisonError::into_inner);
        let Some(socket) = native.as_ref() else {
            return false;
        };
        match message {
            SocketMessage::Text(bytes) => {
                self.server.calls.socket_send(socket, SOCKET_TEXT, &bytes)
            }
            SocketMessage::Binary(bytes) => {
                self.server.calls.socket_send(socket, SOCKET_BINARY, &bytes)
            }
        }
    }

    fn next(&self) -> Option<SocketMessage> {
        let _one_reader = self
            .slot
            .reading
            .lock()
            .unwrap_or_else(PoisonError::into_inner);
        let native = self
            .slot
            .native
            .read()
            .unwrap_or_else(PoisonError::into_inner);
        let (kind, bytes) = self.server.calls.socket_next(native.as_ref()?);
        match kind {
            SOCKET_TEXT => Some(SocketMessage::Text(bytes)),
            SOCKET_BINARY => Some(SocketMessage::Binary(bytes)),
            _ => None,
        }
    }

    fn close_input(&self) {
        if let Some(socket) = self
            .slot
            .native
            .read()
            .unwrap_or_else(PoisonError::into_inner)
            .as_ref()
        {
            self.server.calls.socket_close_input(socket);
        }
    }
}

impl Drop for LlamaSocket {
    fn drop(&mut self) {
        self.slot.end(&self.server.calls);
    }
}

/// Cancels the request when its answer is no longer awaited.
struct CancelOnDrop(Option<CancelFlag>);

impl CancelOnDrop {
    fn disarm(mut self) {
        self.0 = None;
    }
}

impl Drop for CancelOnDrop {
    fn drop(&mut self) {
        if let Some(cancel) = self.0.take() {
            cancel.cancel();
        }
    }
}

/// A streamed response's chunks. Each read blocks until the server has the next one.
struct Chunks {
    server: Arc<LlamaServer>,
    slot: Arc<Slot>,
    ended: bool,
}

impl ResponseChunks for Chunks {
    fn next_chunk(&mut self) -> Result<Option<Vec<u8>>, EngineError> {
        while !self.ended {
            let mut native = self.slot.native();
            let Some(response) = native.as_mut() else {
                // Freed by an unload: the stream ends where it was.
                self.ended = true;
                break;
            };
            let chunk = self.server.calls.response_next(response);
            if chunk.status != CHUNK_MORE {
                self.ended = true;
                if let Some(response) = native.take() {
                    self.server.calls.response_free(response);
                }
                if chunk.status != CHUNK_LAST {
                    let message = String::from_utf8_lossy(&chunk.bytes);
                    return Err(EngineError::EngineFailure(format!(
                        "{STREAM_FAILED}{message}"
                    )));
                }
            }
            if !chunk.bytes.is_empty() {
                return Ok(Some(chunk.bytes));
            }
        }
        Ok(None)
    }
}

impl Drop for Chunks {
    fn drop(&mut self) {
        self.slot.cancel.cancel();
        if let Some(response) = self.slot.native().take() {
            self.server.calls.response_free(response);
        }
    }
}

/// `tl_stop_fn`: the request's cancel flag.
unsafe extern "C" fn stop_requested(data: *mut c_void) -> bool {
    // SAFETY: `data` is the slot's flag, which outlives the response that reads it.
    unsafe { &*data.cast::<AtomicBool>() }.load(Ordering::SeqCst)
}

/// A request's strings as the library takes them.
struct RequestStrings {
    method: CString,
    path: CString,
    query: Option<CString>,
    headers: Option<CString>,
    files: Vec<(CString, CString, CString)>,
}

impl RequestStrings {
    fn of(request: &ServeRequest) -> Result<RequestStrings, EngineError> {
        let headers: String = request
            .headers
            .iter()
            .map(|(name, value)| format!("{name}: {value}\n"))
            .collect();
        Ok(RequestStrings {
            method: c_string(&request.method.to_ascii_uppercase(), "method")?,
            path: c_string(&request.path, "path")?,
            query: request
                .query
                .as_deref()
                .map(|query| c_string(query, "query"))
                .transpose()?,
            headers: (!headers.is_empty())
                .then(|| c_string(&headers, "headers"))
                .transpose()?,
            files: request
                .files
                .iter()
                .map(|file| {
                    Ok((
                        c_string(&file.field, "file field")?,
                        c_string(&file.filename, "file name")?,
                        c_string(&file.content_type, "file type")?,
                    ))
                })
                .collect::<Result<_, EngineError>>()?,
        })
    }
}

fn c_string(text: &str, what: &str) -> Result<CString, EngineError> {
    CString::new(text).map_err(|_| EngineError::InvalidRequest {
        param: None,
        reason: turbollm_engine::InvalidReason::Other,
        message: format!("The request's {what} holds a NUL character."),
    })
}
