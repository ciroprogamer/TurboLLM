/* The C ABI of the in-app llama.cpp engine. ABI 5: llama-server's own engine (llama.cpp's server-context library)
 * runs inside the library, and requests reach its handlers directly, without a socket. The only symbols a variant
 * library exports.
 * No C++ exception crosses it. Calls may come from any thread; one response is used by one thread at a time. */
#ifndef TL_LLAMA_H
#define TL_LLAMA_H

#include <stdbool.h>
#include <stddef.h>
#include <stdint.h>

#ifdef __cplusplus
extern "C" {
#endif

#define TL_LLAMA_ABI 5
typedef struct tl_server   tl_server;
typedef struct tl_response tl_response;
typedef struct tl_socket   tl_socket;
typedef struct { const char * ptr; size_t len; } tl_str;  /* borrowed: valid as long as the call that gives it says */
/* Overall load progress from 0 to 1 across the model, the draft and the projector; called on the opening thread. */
typedef void (*tl_progress_fn)(float progress, void * data);
/* Polled while a request is served, on the thread serving it (tl_llama_server_request, tl_llama_response_next):
 * true = the client is gone, and the request stops. */
typedef bool (*tl_stop_fn)(void * data);

/* Where the layers run (docs/android-fork-guide.md of the llama.cpp fork, section 4.5). */
enum { TL_MODE_AUTO = 0, TL_MODE_CPU = 1, TL_MODE_HYBRID = 2, TL_MODE_GPU = 3 };
enum { TL_GPU_BACKEND_AUTO = 0, TL_GPU_BACKEND_OPENCL = 1, TL_GPU_BACKEND_VULKAN = 2 };
/* The KV cache: llama.cpp's default (grows on a GPU, full size on the CPU), grows everywhere, or full size at load. */
enum { TL_KV_ALLOC_DEFAULT = 0, TL_KV_ALLOC_GROW = 1, TL_KV_ALLOC_FULL = 2 };

typedef struct {
    const char * model_path;  /* the GGUF to load (its first split); -m in the arguments is refused */
    int32_t      mode;        /* TL_MODE_* */
    int32_t      gpu_backend; /* TL_GPU_BACKEND_* */
    int32_t      gpu_layers;  /* TL_MODE_GPU: layers on the GPU, < 0 = as many as fit (llama.cpp's auto) */
    int32_t      kv_alloc;    /* TL_KV_ALLOC_* */
    const char * log_path;    /* llama-server's own log goes to this file; NULL = stdout and stderr, as llama-server */
} tl_open_settings;

/* One file of a multipart request. As llama-server does, the form's text fields go in the body as a JSON object. */
typedef struct {
    const char *    field;
    const char *    filename;
    const char *    content_type;
    const uint8_t * data;
    size_t          len;
} tl_file;

typedef struct {
    const char *    method;      /* "GET", "POST" or "DELETE" */
    const char *    path;        /* "/v1/chat/completions" */
    const char *    query;       /* after the '?', as sent (percent-encoded); NULL = none */
    const char *    headers;     /* "Name: value" lines separated by '\n'; NULL = none */
    const char *    body;
    size_t          body_len;
    const tl_file * files;
    size_t          n_files;
    tl_stop_fn      should_stop; /* NULL = never */
    void *          stop_data;
} tl_request;

uint32_t      tl_llama_abi_version(void);
void          tl_llama_backend_init(void);               /* idempotent (call_once inside the library) */
/* args: llama-server's command-line options, without the program name, parsed by llama.cpp itself. Options that
 * download, open the network, run commands, write files, choose devices or exit are refused, with a message naming
 * them. Blocks until the model is loaded. NULL on failure, with the message in error. */
tl_server *   tl_llama_server_open(const char * const * args, size_t n_args, const tl_open_settings * settings,
                                   tl_progress_fn progress, void * progress_data, char * error, size_t error_len);
tl_str        tl_llama_server_notes(const tl_server *);  /* one line per note on where it runs and why */
/* What llama-server prints for --version and then --help, for this library's llama.cpp: the options
 * tl_llama_server_open takes (some refused there). Valid for the library's life; needs no backend_init. */
tl_str        tl_llama_server_usage(void);
int32_t       tl_llama_server_mode(const tl_server *);   /* the TL_MODE_* that ran, never AUTO */
/* Serves one request with llama-server's handler for its method and path. Never NULL: a failure is an error
 * response in llama-server's format (404 for a path it does not serve here). */
tl_response * tl_llama_server_request(tl_server *, const tl_request * request);
int32_t       tl_llama_response_status(const tl_response *);
tl_str        tl_llama_response_content_type(const tl_response *); /* valid for the response's life */
tl_str        tl_llama_response_headers(const tl_response *);      /* "Name: value" lines, each ended by '\n' */
bool          tl_llama_response_is_stream(const tl_response *);
tl_str        tl_llama_response_body(const tl_response *); /* not a stream: the whole body */
/* A stream's next chunk (possibly empty), valid until the next call on the response; blocks until it is ready.
 * 1 = more may follow, 0 = that was the last, -1 = failed (the chunk is the message). */
int32_t       tl_llama_response_next(tl_response *, tl_str * chunk);
void          tl_llama_response_free(tl_response *);
/* A WebSocket session with llama-server's handler for the request's path (/v1/realtime, the only one served here),
 * which runs on a thread of its own until the session ends. Only the request's path, query and headers are used.
 * NULL on failure, with the message in error. */
enum { TL_SOCKET_CLOSED = 0, TL_SOCKET_TEXT = 1, TL_SOCKET_BINARY = 2 };
tl_socket *   tl_llama_socket_open(tl_server *, const tl_request * request, char * error, size_t error_len);
/* A client message, TL_SOCKET_TEXT or TL_SOCKET_BINARY, for the handler; false once the session ended. */
bool          tl_llama_socket_send(tl_socket *, int32_t kind, const char * data, size_t len);
/* The handler's next message, valid until the next tl_llama_socket_next on the socket; blocks until there is one.
 * TL_SOCKET_CLOSED once the handler closed the socket or ended and every message it wrote was read, and at once after
 * tl_llama_socket_close_input. */
int32_t       tl_llama_socket_next(tl_socket *, tl_str * message);
/* The client is gone: the handler's reads end and it stops waiting. From any thread, also while one is in next. */
void          tl_llama_socket_close_input(tl_socket *);
void          tl_llama_socket_free(tl_socket *);         /* ends the session and waits for its handler */
void          tl_llama_server_close(tl_server *);        /* every response and socket of the server must be freed first */
#ifdef TURBOLLM_TEST_PROBES
int32_t       tl_llama_live_servers(void);               /* host test builds only */
typedef struct { bool known; uint64_t parameters; bool moe; } tl_model_shape;
void          tl_llama_model_shape(const char * path, tl_model_shape * out); /* what Auto reads; host test builds only */
#endif

#ifdef __cplusplus
}
#endif

#endif /* TL_LLAMA_H */
