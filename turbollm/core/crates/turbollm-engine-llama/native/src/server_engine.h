#pragma once

#include "placement.h"

#include <cstdint>
#include <functional>
#include <map>
#include <memory>
#include <stdexcept>
#include <string>
#include <vector>

struct server_http_req;
struct server_http_res;

namespace turbollm {

// The KV cache: llama.cpp's default (grows on a GPU, full size on the CPU), grows everywhere, or full size at load.
enum class kv_allocation { llama_default, grow, full };

struct open_settings {
    std::string   model_path;
    run_mode      mode       = run_mode::automatic;
    gpu_api       api        = gpu_api::automatic;
    int32_t       gpu_layers = -1;  // run_mode::gpu: < 0 = as many as fit (llama.cpp's auto)
    kv_allocation kv         = kv_allocation::llama_default;
    std::string   log_path;         // empty = llama-server's stdout and stderr
};

// A load that could not happen, with a message for the person who asked for it.
class open_error : public std::runtime_error {
public:
    using std::runtime_error::runtime_error;
};

// A WebSocket session with llama-server's handler for its path (/v1/realtime), which runs on a thread of its own for
// the session's life, reading the client's messages and writing its own as llama-server's socket would carry them.
// Thread-safe: push, next and close_input may be called from different threads. Destroying it ends the session: the
// handler's reads end, and its thread is joined.
class socket_session {
public:
    enum : int { closed = 0, text = 1, binary = 2 };
    virtual ~socket_session() = default;
    // A client message (text or binary) for the handler; false once the session ended.
    virtual bool push(int kind, std::string message) = 0;
    // The handler's next message, waiting for one: its kind, or closed once the handler closed the socket or ended and
    // every message it wrote was read, and at once after close_input.
    virtual int  next(std::string & message) = 0;
    // The client is gone: the handler's reads end and the socket reads as closed to it, so it stops waiting.
    virtual void close_input() = 0;
};

// llama-server's engine (llama.cpp's server-context library) running in this process: the model, its slots and the
// loop that runs them, and llama-server's request handlers, called directly instead of through its HTTP server.
class server_engine {
public:
    using progress_report = std::function<void(float)>;

    // args are llama-server's options without the program name. Throws open_error.
    static std::unique_ptr<server_engine> open(const std::vector<std::string> & args, const open_settings & settings,
                                               const progress_report & progress);
    ~server_engine();
    server_engine(const server_engine &)             = delete;
    server_engine & operator=(const server_engine &) = delete;

    // llama-server's handler for the method and the request's path; never throws, a failure is an error response.
    // A path's parameters ("/slots/:id_slot") join the request's params. The response may keep a pointer to the
    // request, which must outlive it.
    std::unique_ptr<server_http_res> serve(const std::string & method, server_http_req & request) const;

    // A session with llama-server's WebSocket handler for the path (only /v1/realtime). Throws open_error for a path
    // with no socket here. The session must end before the server closes.
    std::unique_ptr<socket_session> open_socket(const std::string & path, const std::string & query,
                                                std::map<std::string, std::string> headers) const;

    const std::string & notes() const noexcept { return notes_; }
    run_mode            mode() const noexcept { return mode_; }

    // How a route's path is matched: its segments, ":name" taking any one segment as a parameter.
    struct route;
    // The running server and what it changed in the process (server_engine.cpp).
    struct state;

private:
    server_engine() = default;

    std::unique_ptr<state> state_;
    std::string            notes_;
    run_mode               mode_ = run_mode::cpu;
};

// What llama-server prints for --version and then --help: the options open() parses, built once.
const std::string & llama_server_usage();

// A query string's parameters, decoded as cpp-httplib decodes them for llama-server ('+' is a space).
std::map<std::string, std::string> query_parameters(const std::string & query);

}  // namespace turbollm
