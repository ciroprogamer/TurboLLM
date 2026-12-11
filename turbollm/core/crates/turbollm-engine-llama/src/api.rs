//! The engine library's C function table (`native/include/tl_llama.h`, ABI 5: llama-server's engine
//! in-process), resolved once per backend instance from the variant library that opened.
//! `LlamaCalls` is the table as the model sees it, so tests can stand in a fake.

use std::ffi::{CStr, CString, c_char, c_void};
use std::ptr::NonNull;

use libloading::Library;
use turbollm_engine::EngineError;

/// `TL_LLAMA_ABI`: the only header version this core speaks.
pub const ABI_VERSION: u32 = 5;

/// `TL_MODE_*`: where the layers run.
pub const TL_MODE_AUTO: i32 = 0;
pub const TL_MODE_CPU: i32 = 1;
pub const TL_MODE_HYBRID: i32 = 2;
pub const TL_MODE_GPU: i32 = 3;

/// `TL_GPU_BACKEND_*`.
pub const TL_GPU_BACKEND_AUTO: i32 = 0;
pub const TL_GPU_BACKEND_OPENCL: i32 = 1;
pub const TL_GPU_BACKEND_VULKAN: i32 = 2;

/// `TL_KV_ALLOC_*`.
pub const TL_KV_ALLOC_DEFAULT: i32 = 0;
pub const TL_KV_ALLOC_GROW: i32 = 1;
pub const TL_KV_ALLOC_FULL: i32 = 2;

/// `tl_llama_response_next`: more may follow, that was the last, or it failed.
pub const CHUNK_MORE: i32 = 1;
pub const CHUNK_LAST: i32 = 0;
pub const CHUNK_FAILED: i32 = -1;

/// `TL_SOCKET_*`: a socket message's kind, or the session's end.
pub const SOCKET_CLOSED: i32 = 0;
pub const SOCKET_TEXT: i32 = 1;
pub const SOCKET_BINARY: i32 = 2;

/// `tl_progress_fn`: the load's progress from 0 to 1.
pub type ProgressFn = unsafe extern "C" fn(progress: f32, data: *mut c_void);
/// `tl_stop_fn`: polled while a request is served; true stops it.
pub type StopFn = unsafe extern "C" fn(data: *mut c_void) -> bool;

/// Where and how the server's model is placed: `tl_open_settings` without its strings.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub struct Placement {
    pub mode: i32,
    pub gpu_backend: i32,
    /// `TL_MODE_GPU`: layers on the GPU, < 0 for as many as fit.
    pub gpu_layers: i32,
    pub kv_alloc: i32,
}

impl Default for Placement {
    fn default() -> Self {
        Placement {
            mode: TL_MODE_AUTO,
            gpu_backend: TL_GPU_BACKEND_AUTO,
            gpu_layers: -1,
            kv_alloc: TL_KV_ALLOC_DEFAULT,
        }
    }
}

/// What `tl_llama_server_open` takes. The progress data pointer belongs to the caller.
#[derive(Debug, Clone, Copy)]
pub struct OpenRequest<'a> {
    pub model_path: &'a CStr,
    pub args: &'a [CString],
    pub placement: Placement,
    pub log_path: Option<&'a CStr>,
    pub progress: Option<ProgressFn>,
    pub progress_data: *mut c_void,
}

/// One request, as `tl_request` carries it.
#[derive(Debug, Clone, Copy)]
pub struct RawRequest<'a> {
    pub method: &'a CStr,
    pub path: &'a CStr,
    pub query: Option<&'a CStr>,
    pub headers: Option<&'a CStr>,
    pub body: &'a [u8],
    pub files: &'a [RawFile<'a>],
    pub should_stop: Option<StopFn>,
    pub stop_data: *mut c_void,
}

#[derive(Debug, Clone, Copy)]
pub struct RawFile<'a> {
    pub field: &'a CStr,
    pub filename: &'a CStr,
    pub content_type: &'a CStr,
    pub data: &'a [u8],
}

/// A live `tl_server`. Only `LlamaCalls::server_open` makes one and only `server_close` ends one.
#[derive(Debug)]
pub struct Server(NonNull<c_void>);

// SAFETY: the library serves a `tl_server` from any thread, several requests at once
// (tl_llama.h); only `server_close` needs every other call done, which ownership enforces.
unsafe impl Send for Server {}
unsafe impl Sync for Server {}

impl Server {
    /// # Safety
    /// `server` must be what the same table's `server_open` returned, not yet closed.
    pub unsafe fn from_raw(server: NonNull<c_void>) -> Server {
        Server(server)
    }

    pub fn as_ptr(&self) -> *mut c_void {
        self.0.as_ptr()
    }
}

/// A live `tl_response`, freed only by `response_free`.
#[derive(Debug)]
pub struct Response(NonNull<c_void>);

// SAFETY: a response has no thread affinity; one thread uses it at a time, which `&mut` enforces.
unsafe impl Send for Response {}

impl Response {
    /// # Safety
    /// `response` must be what the same table's `server_request` returned, not yet freed.
    pub unsafe fn from_raw(response: NonNull<c_void>) -> Response {
        Response(response)
    }

    pub fn as_ptr(&self) -> *mut c_void {
        self.0.as_ptr()
    }
}

/// A live `tl_socket`, freed only by `socket_free`.
#[derive(Debug)]
pub struct Socket(NonNull<c_void>);

// SAFETY: the library takes a socket's send and close_input from any thread, also while another
// thread waits in next (tl_llama.h); only `socket_free` needs every other call done, which
// ownership enforces.
unsafe impl Send for Socket {}
unsafe impl Sync for Socket {}

impl Socket {
    /// # Safety
    /// `socket` must be what the same table's `socket_open` returned, not yet freed.
    pub unsafe fn from_raw(socket: NonNull<c_void>) -> Socket {
        Socket(socket)
    }

    pub fn as_ptr(&self) -> *mut c_void {
        self.0.as_ptr()
    }
}

/// A response's head: everything but its body.
#[derive(Debug, Clone, Default, PartialEq, Eq)]
pub struct Head {
    pub status: u16,
    pub content_type: String,
    /// "Name: value" pairs, as the handler set them.
    pub headers: Vec<(String, String)>,
    pub is_stream: bool,
}

/// One `tl_llama_response_next`: `CHUNK_MORE`, `CHUNK_LAST` or `CHUNK_FAILED`, and the chunk (the
/// message when it failed).
#[derive(Debug, Clone, Default, PartialEq, Eq)]
pub struct Chunk {
    pub status: i32,
    pub bytes: Vec<u8>,
}

/// The library's functions, as the model calls them.
pub trait LlamaCalls {
    fn backend_init(&self);
    /// # Safety
    /// `progress_data` must be what `progress` reads, alive for the call.
    unsafe fn server_open(&self, request: &OpenRequest<'_>) -> Result<Server, String>;
    fn server_notes(&self, server: &Server) -> String;
    /// llama-server's `--version` and `--help` text for this library's llama.cpp; empty when the
    /// library could not build it.
    fn server_usage(&self) -> String {
        String::new()
    }
    fn server_mode(&self, server: &Server) -> i32;
    /// # Safety
    /// `stop_data` must be what `should_stop` reads, alive until the response is freed.
    unsafe fn server_request(&self, server: &Server, request: &RawRequest<'_>) -> Option<Response>;
    fn response_head(&self, response: &Response) -> Head;
    fn response_body(&self, response: &Response) -> Vec<u8>;
    fn response_next(&self, response: &mut Response) -> Chunk;
    fn response_free(&self, response: Response);
    /// A WebSocket session with the handler for the request's path (`/v1/realtime`); the message
    /// when there is none. A library without sockets refuses.
    ///
    /// # Safety
    /// The request's strings must be alive for the call.
    unsafe fn socket_open(
        &self,
        server: &Server,
        request: &RawRequest<'_>,
    ) -> Result<Socket, String> {
        let _ = (server, request);
        Err(NO_SOCKETS.to_owned())
    }
    /// A client message (`SOCKET_TEXT` or `SOCKET_BINARY`); false once the session ended.
    fn socket_send(&self, socket: &Socket, kind: i32, data: &[u8]) -> bool {
        let _ = (socket, kind, data);
        false
    }
    /// The handler's next message and its kind, `SOCKET_CLOSED` once the session ended. Blocks;
    /// one thread at a time.
    fn socket_next(&self, socket: &Socket) -> (i32, Vec<u8>) {
        let _ = socket;
        (SOCKET_CLOSED, Vec::new())
    }
    fn socket_close_input(&self, socket: &Socket) {
        let _ = socket;
    }
    fn socket_free(&self, socket: Socket) {
        let _ = socket;
    }
    fn server_close(&self, server: Server);
}

const NO_SOCKETS: &str = "The llama.cpp library serves no WebSocket.";

/// The table of a library still loaded; dropped with it.
pub struct LlamaApi {
    table: Table,
    _library: Library,
}

impl LlamaApi {
    pub fn resolve(library: Library) -> Result<LlamaApi, EngineError> {
        // SAFETY: each type below is the header's signature for the symbol it is read with, and
        // the pointers are used only while `_library` keeps the library loaded.
        unsafe {
            let abi_version: AbiVersionFn = function(&library, "tl_llama_abi_version")?;
            require_abi(abi_version())?;
            let table = Table {
                backend_init: function(&library, "tl_llama_backend_init")?,
                server_open: function(&library, "tl_llama_server_open")?,
                server_notes: function(&library, "tl_llama_server_notes")?,
                server_usage: function(&library, "tl_llama_server_usage")?,
                server_mode: function(&library, "tl_llama_server_mode")?,
                server_request: function(&library, "tl_llama_server_request")?,
                response_status: function(&library, "tl_llama_response_status")?,
                response_content_type: function(&library, "tl_llama_response_content_type")?,
                response_headers: function(&library, "tl_llama_response_headers")?,
                response_is_stream: function(&library, "tl_llama_response_is_stream")?,
                response_body: function(&library, "tl_llama_response_body")?,
                response_next: function(&library, "tl_llama_response_next")?,
                response_free: function(&library, "tl_llama_response_free")?,
                socket_open: function(&library, "tl_llama_socket_open")?,
                socket_send: function(&library, "tl_llama_socket_send")?,
                socket_next: function(&library, "tl_llama_socket_next")?,
                socket_close_input: function(&library, "tl_llama_socket_close_input")?,
                socket_free: function(&library, "tl_llama_socket_free")?,
                server_close: function(&library, "tl_llama_server_close")?,
            };
            Ok(LlamaApi {
                table,
                _library: library,
            })
        }
    }
}

const OPEN_ERROR_CAPACITY: usize = 2048;

// SAFETY (every call below): the table holds the header's functions of a library still loaded, a
// `Server` is a live server of this table and a `Response` a live response of it. Borrowed `tl_str`s
// are copied before the next call that could change them.
impl LlamaCalls for LlamaApi {
    fn backend_init(&self) {
        unsafe { (self.table.backend_init)() }
    }

    unsafe fn server_open(&self, request: &OpenRequest<'_>) -> Result<Server, String> {
        let mut error = [0 as c_char; OPEN_ERROR_CAPACITY];
        let args: Vec<*const c_char> = request.args.iter().map(|arg| arg.as_ptr()).collect();
        let settings = NativeOpenSettings {
            model_path: request.model_path.as_ptr(),
            mode: request.placement.mode,
            gpu_backend: request.placement.gpu_backend,
            gpu_layers: request.placement.gpu_layers,
            kv_alloc: request.placement.kv_alloc,
            log_path: request.log_path.map_or(std::ptr::null(), CStr::as_ptr),
        };
        let server = unsafe {
            (self.table.server_open)(
                args.as_ptr(),
                args.len(),
                &settings,
                request.progress,
                request.progress_data,
                error.as_mut_ptr(),
                error.len(),
            )
        };
        match NonNull::new(server) {
            Some(server) => Ok(Server(server)),
            None => Err(unsafe { CStr::from_ptr(error.as_ptr()) }
                .to_string_lossy()
                .into_owned()),
        }
    }

    fn server_notes(&self, server: &Server) -> String {
        unsafe { (self.table.server_notes)(server.as_ptr()).text() }
    }

    fn server_usage(&self) -> String {
        unsafe { (self.table.server_usage)().text() }
    }

    fn server_mode(&self, server: &Server) -> i32 {
        unsafe { (self.table.server_mode)(server.as_ptr()) }
    }

    unsafe fn server_request(&self, server: &Server, request: &RawRequest<'_>) -> Option<Response> {
        let files: Vec<NativeFile> = request
            .files
            .iter()
            .map(|file| NativeFile {
                field: file.field.as_ptr(),
                filename: file.filename.as_ptr(),
                content_type: file.content_type.as_ptr(),
                data: file.data.as_ptr(),
                len: file.data.len(),
            })
            .collect();
        let native = NativeRequest {
            method: request.method.as_ptr(),
            path: request.path.as_ptr(),
            query: request.query.map_or(std::ptr::null(), CStr::as_ptr),
            headers: request.headers.map_or(std::ptr::null(), CStr::as_ptr),
            body: request.body.as_ptr().cast::<c_char>(),
            body_len: request.body.len(),
            files: files.as_ptr(),
            n_files: files.len(),
            should_stop: request.should_stop,
            stop_data: request.stop_data,
        };
        let response = unsafe { (self.table.server_request)(server.as_ptr(), &native) };
        NonNull::new(response).map(Response)
    }

    fn response_head(&self, response: &Response) -> Head {
        let raw = response.as_ptr();
        unsafe {
            Head {
                status: u16::try_from((self.table.response_status)(raw)).unwrap_or(500),
                content_type: (self.table.response_content_type)(raw).text(),
                headers: header_pairs(&(self.table.response_headers)(raw).text()),
                is_stream: (self.table.response_is_stream)(raw),
            }
        }
    }

    fn response_body(&self, response: &Response) -> Vec<u8> {
        unsafe {
            (self.table.response_body)(response.as_ptr())
                .bytes()
                .to_vec()
        }
    }

    fn response_next(&self, response: &mut Response) -> Chunk {
        let mut chunk = TlStr::EMPTY;
        let status = unsafe { (self.table.response_next)(response.as_ptr(), &mut chunk) };
        Chunk {
            status,
            bytes: unsafe { chunk.bytes() }.to_vec(),
        }
    }

    fn response_free(&self, response: Response) {
        unsafe { (self.table.response_free)(response.as_ptr()) }
    }

    unsafe fn socket_open(
        &self,
        server: &Server,
        request: &RawRequest<'_>,
    ) -> Result<Socket, String> {
        let mut error = [0 as c_char; OPEN_ERROR_CAPACITY];
        let native = NativeRequest {
            method: request.method.as_ptr(),
            path: request.path.as_ptr(),
            query: request.query.map_or(std::ptr::null(), CStr::as_ptr),
            headers: request.headers.map_or(std::ptr::null(), CStr::as_ptr),
            body: std::ptr::null(),
            body_len: 0,
            files: std::ptr::null(),
            n_files: 0,
            should_stop: None,
            stop_data: std::ptr::null_mut(),
        };
        let socket = unsafe {
            (self.table.socket_open)(server.as_ptr(), &native, error.as_mut_ptr(), error.len())
        };
        NonNull::new(socket).map(Socket).ok_or_else(|| {
            // SAFETY: the library NUL-terminates the message it writes, within the buffer.
            unsafe { CStr::from_ptr(error.as_ptr()) }
                .to_string_lossy()
                .into_owned()
        })
    }

    fn socket_send(&self, socket: &Socket, kind: i32, data: &[u8]) -> bool {
        unsafe {
            (self.table.socket_send)(
                socket.as_ptr(),
                kind,
                data.as_ptr().cast::<c_char>(),
                data.len(),
            )
        }
    }

    fn socket_next(&self, socket: &Socket) -> (i32, Vec<u8>) {
        let mut message = TlStr::EMPTY;
        let kind = unsafe { (self.table.socket_next)(socket.as_ptr(), &mut message) };
        (kind, unsafe { message.bytes() }.to_vec())
    }

    fn socket_close_input(&self, socket: &Socket) {
        unsafe { (self.table.socket_close_input)(socket.as_ptr()) }
    }

    fn socket_free(&self, socket: Socket) {
        unsafe { (self.table.socket_free)(socket.as_ptr()) }
    }

    fn server_close(&self, server: Server) {
        unsafe { (self.table.server_close)(server.as_ptr()) }
    }
}

/// "Name: value" lines, each ended by '\n'.
pub fn header_pairs(text: &str) -> Vec<(String, String)> {
    text.lines()
        .filter_map(|line| line.split_once(':'))
        .map(|(name, value)| (name.trim().to_owned(), value.trim().to_owned()))
        .filter(|(name, _)| !name.is_empty())
        .collect()
}

fn require_abi(version: u32) -> Result<(), EngineError> {
    if version == ABI_VERSION {
        return Ok(());
    }
    Err(crate::llama_unavailable(format!(
        "The llama.cpp library speaks C ABI {version}; this core needs {ABI_VERSION}."
    )))
}

/// # Safety
/// `F` must be the symbol's real signature.
unsafe fn function<F: Copy>(library: &Library, name: &str) -> Result<F, EngineError> {
    let symbol = unsafe { library.get::<F>(name.as_bytes()) }.map_err(|error| {
        crate::llama_unavailable(format!("The llama.cpp library has no {name}: {error}"))
    })?;
    Ok(*symbol)
}

/// `tl_str`.
#[repr(C)]
pub struct TlStr {
    ptr: *const c_char,
    len: usize,
}

impl TlStr {
    const EMPTY: TlStr = TlStr {
        ptr: std::ptr::null(),
        len: 0,
    };

    unsafe fn bytes(&self) -> &[u8] {
        if self.ptr.is_null() {
            return &[];
        }
        unsafe { std::slice::from_raw_parts(self.ptr.cast::<u8>(), self.len) }
    }

    unsafe fn text(&self) -> String {
        String::from_utf8_lossy(unsafe { self.bytes() }).into_owned()
    }
}

/// `tl_open_settings`.
#[repr(C)]
pub struct NativeOpenSettings {
    pub model_path: *const c_char,
    pub mode: i32,
    pub gpu_backend: i32,
    pub gpu_layers: i32,
    pub kv_alloc: i32,
    pub log_path: *const c_char,
}

/// `tl_file`.
#[repr(C)]
pub struct NativeFile {
    pub field: *const c_char,
    pub filename: *const c_char,
    pub content_type: *const c_char,
    pub data: *const u8,
    pub len: usize,
}

/// `tl_request`.
#[repr(C)]
pub struct NativeRequest {
    pub method: *const c_char,
    pub path: *const c_char,
    pub query: *const c_char,
    pub headers: *const c_char,
    pub body: *const c_char,
    pub body_len: usize,
    pub files: *const NativeFile,
    pub n_files: usize,
    pub should_stop: Option<StopFn>,
    pub stop_data: *mut c_void,
}

type RawServer = *mut c_void;
type RawResponse = *mut c_void;
type RawSocket = *mut c_void;
type AbiVersionFn = unsafe extern "C" fn() -> u32;

struct Table {
    backend_init: unsafe extern "C" fn(),
    server_open: unsafe extern "C" fn(
        *const *const c_char,
        usize,
        *const NativeOpenSettings,
        Option<ProgressFn>,
        *mut c_void,
        *mut c_char,
        usize,
    ) -> RawServer,
    server_notes: unsafe extern "C" fn(RawServer) -> TlStr,
    server_usage: unsafe extern "C" fn() -> TlStr,
    server_mode: unsafe extern "C" fn(RawServer) -> i32,
    server_request: unsafe extern "C" fn(RawServer, *const NativeRequest) -> RawResponse,
    response_status: unsafe extern "C" fn(RawResponse) -> i32,
    response_content_type: unsafe extern "C" fn(RawResponse) -> TlStr,
    response_headers: unsafe extern "C" fn(RawResponse) -> TlStr,
    response_is_stream: unsafe extern "C" fn(RawResponse) -> bool,
    response_body: unsafe extern "C" fn(RawResponse) -> TlStr,
    response_next: unsafe extern "C" fn(RawResponse, *mut TlStr) -> i32,
    response_free: unsafe extern "C" fn(RawResponse),
    socket_open:
        unsafe extern "C" fn(RawServer, *const NativeRequest, *mut c_char, usize) -> RawSocket,
    socket_send: unsafe extern "C" fn(RawSocket, i32, *const c_char, usize) -> bool,
    socket_next: unsafe extern "C" fn(RawSocket, *mut TlStr) -> i32,
    socket_close_input: unsafe extern "C" fn(RawSocket),
    socket_free: unsafe extern "C" fn(RawSocket),
    server_close: unsafe extern "C" fn(RawServer),
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn header_lines_become_trimmed_pairs() {
        assert_eq!(
            header_pairs("Content-Type: text/plain\nX-Accel-Buffering: no\n"),
            vec![
                ("Content-Type".to_owned(), "text/plain".to_owned()),
                ("X-Accel-Buffering".to_owned(), "no".to_owned()),
            ]
        );
        assert!(header_pairs("").is_empty());
        assert!(header_pairs("no colon here\n").is_empty());
    }

    #[test]
    fn the_core_speaks_only_its_own_abi() {
        assert!(require_abi(ABI_VERSION).is_ok());
        assert!(require_abi(4).is_err());
    }
}
