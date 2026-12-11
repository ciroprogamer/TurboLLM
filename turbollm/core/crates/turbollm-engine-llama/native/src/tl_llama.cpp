// The C edge of the in-app llama.cpp engine. Every call that can fail is wrapped in guarded(): no C++ exception ever
// crosses it. A failed open writes its message into the caller's buffer; a failed request is an error response.
// Everything else is built hidden; the header's declarations are what the library exports (on Windows the generated
// .def file of CMakeLists.txt names them instead).
#if !defined(_WIN32)
#    pragma GCC visibility push(default)
#endif
#include "tl_llama.h"
#if !defined(_WIN32)
#    pragma GCC visibility pop
#endif

#include "llama.h"
#include "llama_log.h"
#include "placement.h"
#include "server-http.h"
#include "server_engine.h"

#ifdef TURBOLLM_TEST_PROBES
#    include "test_probes.h"
#endif

#include <algorithm>
#include <cstring>
#include <exception>
#include <functional>
#include <initializer_list>
#include <memory>
#include <mutex>
#include <new>
#include <string>
#include <utility>

struct tl_server {
    std::unique_ptr<turbollm::server_engine> engine;
};

// The request lives as long as its response: a streamed response reads it (should_stop, and the request itself for a
// resumable stream), so both are freed together, the response first.
struct tl_response {
    std::function<bool()>            stop;
    std::unique_ptr<server_http_req> request;
    server_http_res_ptr              response;
    std::string                      headers;
    std::string                      chunk;
    bool                             finished  = false;
    bool                             completed = false;
};

struct tl_socket {
    std::unique_ptr<turbollm::socket_session> session;
    std::string                               message;  // the last one next gave
};

namespace {

constexpr tl_str no_text{ "", 0 };

// NUL-terminated and cut to fit; a buffer of no size gets nothing.
void copy_message(const std::string & message, char * buffer, size_t capacity) noexcept {
    if (buffer == nullptr || capacity == 0) {
        return;
    }
    const size_t length = std::min(message.size(), capacity - 1);
    std::memcpy(buffer, message.data(), length);
    buffer[length] = '\0';
}

const char * what_of(const std::exception & error) noexcept {
    return error.what();
}

template <typename Enum>
Enum one_of(int32_t value, std::initializer_list<std::pair<int32_t, Enum>> known, const char * what) {
    for (const auto & [number, meaning] : known) {
        if (number == value) {
            return meaning;
        }
    }
    throw turbollm::open_error(std::string("Unknown ") + what + " " + std::to_string(value) + ".");
}

turbollm::open_settings settings_of(const tl_open_settings * settings) {
    using turbollm::gpu_api;
    using turbollm::kv_allocation;
    using turbollm::run_mode;
    if (settings == nullptr) {
        throw turbollm::open_error("No load settings were given.");
    }
    turbollm::open_settings out;
    out.model_path = settings->model_path != nullptr ? settings->model_path : "";
    out.mode       = one_of<run_mode>(settings->mode, { { TL_MODE_AUTO, run_mode::automatic }, { TL_MODE_CPU, run_mode::cpu },
                                                        { TL_MODE_HYBRID, run_mode::hybrid }, { TL_MODE_GPU, run_mode::gpu } },
                                      "mode");
    out.api        = one_of<gpu_api>(settings->gpu_backend, { { TL_GPU_BACKEND_AUTO, gpu_api::automatic },
                                                              { TL_GPU_BACKEND_OPENCL, gpu_api::opencl },
                                                              { TL_GPU_BACKEND_VULKAN, gpu_api::vulkan } },
                                     "GPU backend");
    out.gpu_layers = settings->gpu_layers;
    out.kv         = one_of<kv_allocation>(settings->kv_alloc, { { TL_KV_ALLOC_DEFAULT, kv_allocation::llama_default },
                                                                 { TL_KV_ALLOC_GROW, kv_allocation::grow },
                                                                 { TL_KV_ALLOC_FULL, kv_allocation::full } },
                                           "KV cache allocation");
    out.log_path   = settings->log_path != nullptr ? settings->log_path : "";
    return out;
}

int32_t mode_code(turbollm::run_mode mode) noexcept {
    switch (mode) {
        case turbollm::run_mode::hybrid:
            return TL_MODE_HYBRID;
        case turbollm::run_mode::gpu:
            return TL_MODE_GPU;
        default:
            return TL_MODE_CPU;
    }
}

tl_str borrowed(const std::string & text) noexcept {
    return { text.data(), text.size() };
}

std::string text_of(const char * text) {
    return text != nullptr ? std::string(text) : std::string();
}

// "Name: value" lines, as the header says.
std::map<std::string, std::string> headers_of(const char * text) {
    std::map<std::string, std::string> headers;
    const std::string                  all = text_of(text);
    size_t                             start = 0;
    while (start < all.size()) {
        size_t end = all.find('\n', start);
        if (end == std::string::npos) {
            end = all.size();
        }
        std::string line = all.substr(start, end - start);
        if (!line.empty() && line.back() == '\r') {
            line.pop_back();
        }
        const size_t colon = line.find(':');
        if (colon != std::string::npos && colon > 0) {
            const size_t value = line.find_first_not_of(' ', colon + 1);
            headers[line.substr(0, colon)] = value == std::string::npos ? "" : line.substr(value);
        }
        start = end + 1;
    }
    return headers;
}

std::map<std::string, uploaded_file> files_of(const tl_request * request) {
    std::map<std::string, uploaded_file> files;
    for (size_t i = 0; i < request->n_files; i++) {
        const tl_file & file = request->files[i];
        files[text_of(file.field)] = uploaded_file{
            raw_buffer(file.data, file.data + file.len),
            text_of(file.filename),
            text_of(file.content_type),
        };
    }
    return files;
}

// A response for a failure outside llama-server's handlers (out of memory, a missing request): its error format.
server_http_res_ptr failure_response(const std::string & message) {
    auto response          = std::make_unique<server_http_res>();
    response->status       = 500;
    std::string escaped;
    for (const char c : message) {
        if (c == '"' || c == '\\') {
            escaped.push_back('\\');
            escaped.push_back(c);
        } else if (static_cast<unsigned char>(c) < 0x20) {
            escaped.push_back(' ');
        } else {
            escaped.push_back(c);
        }
    }
    response->data = "{\"error\":{\"code\":500,\"message\":\"" + escaped + "\",\"type\":\"server_error\"}}";
    return response;
}

void complete(tl_response * response) noexcept {
    if (response->completed || !response->response) {
        return;
    }
    response->completed = true;
    try {
        response->response->on_complete();
    } catch (...) {
        // The response is being freed; nothing can be reported.
    }
}

}  // namespace

uint32_t tl_llama_abi_version(void) {
    return TL_LLAMA_ABI;
}

void tl_llama_backend_init(void) {
    static std::once_flag backend_ready;
    try {
        std::call_once(backend_ready, [] {
            turbollm::route_llama_log();
            llama_backend_init();
        });
    } catch (...) {
        // call_once leaves the flag unset after a throw; the next call tries again.
    }
}

tl_server * tl_llama_server_open(const char * const * args, size_t n_args, const tl_open_settings * settings,
                                 tl_progress_fn progress, void * progress_data, char * error, size_t error_len) {
    try {
        std::vector<std::string> arguments;
        arguments.reserve(n_args);
        for (size_t i = 0; i < n_args; i++) {
            if (args == nullptr || args[i] == nullptr) {
                throw turbollm::open_error("An argument was missing.");
            }
            arguments.emplace_back(args[i]);
        }
        const turbollm::server_engine::progress_report report = [progress, progress_data](float value) {
            if (progress != nullptr) {
                progress(value, progress_data);
            }
        };
        auto server    = std::make_unique<tl_server>();
        server->engine = turbollm::server_engine::open(arguments, settings_of(settings), report);
        copy_message("", error, error_len);
        return server.release();
    } catch (const std::exception & failure) {
        copy_message(what_of(failure), error, error_len);
    } catch (...) {
        copy_message("An unknown native failure occurred.", error, error_len);
    }
    return nullptr;
}

tl_str tl_llama_server_notes(const tl_server * server) {
    return borrowed(server->engine->notes());
}

tl_str tl_llama_server_usage(void) {
    try {
        return borrowed(turbollm::llama_server_usage());
    } catch (...) {
        return { nullptr, 0 };  // read as no text
    }
}

int32_t tl_llama_server_mode(const tl_server * server) {
    return mode_code(server->engine->mode());
}

tl_response * tl_llama_server_request(tl_server * server, const tl_request * request) {
    tl_response * response = nullptr;
    try {
        auto made = std::make_unique<tl_response>();
        if (request == nullptr) {
            made->response = failure_response("No request was given.");
            return made.release();
        }
        const tl_stop_fn should_stop = request->should_stop;
        void *           stop_data   = request->stop_data;
        made->stop = [should_stop, stop_data]() { return should_stop != nullptr && should_stop(stop_data); };
        const std::string query = text_of(request->query);
        made->request = std::make_unique<server_http_req>(server_http_req{
            turbollm::query_parameters(query),
            headers_of(request->headers),
            text_of(request->path),
            query,
            request->body != nullptr ? std::string(request->body, request->body_len) : std::string(),
            files_of(request),
            made->stop,
        });
        response       = made.release();
        response->response = server->engine->serve(text_of(request->method), *response->request);
        if (!response->response) {
            response->response = failure_response("The engine gave no response.");
        }
        for (const auto & [name, value] : response->response->headers) {
            response->headers += name + ": " + value + "\n";
        }
        return response;
    } catch (const std::exception & failure) {
        try {
            if (response == nullptr) {
                response = new tl_response();
            }
            response->response = failure_response(what_of(failure));
            response->headers.clear();
            return response;
        } catch (...) {
        }
    } catch (...) {
    }
    // Out of memory even for the error: no response can be made.
    delete response;
    return nullptr;
}

int32_t tl_llama_response_status(const tl_response * response) {
    return response->response->status;
}

tl_str tl_llama_response_content_type(const tl_response * response) {
    return borrowed(response->response->content_type);
}

tl_str tl_llama_response_headers(const tl_response * response) {
    return borrowed(response->headers);
}

bool tl_llama_response_is_stream(const tl_response * response) {
    return response->response->is_stream();
}

tl_str tl_llama_response_body(const tl_response * response) {
    return response->response->is_stream() ? no_text : borrowed(response->response->data);
}

int32_t tl_llama_response_next(tl_response * response, tl_str * chunk) {
    *chunk = no_text;
    response->chunk.clear();
    if (response->finished || !response->response->is_stream()) {
        return 0;
    }
    try {
        const bool more = response->response->next(response->chunk);
        *chunk          = borrowed(response->chunk);
        if (!more) {
            response->finished = true;
            return 0;
        }
        return 1;
    } catch (const std::exception & failure) {
        response->finished = true;
        try {
            response->chunk = what_of(failure);
        } catch (...) {
            response->chunk.clear();
        }
    } catch (...) {
        response->finished = true;
        response->chunk    = "An unknown native failure occurred.";
    }
    *chunk = borrowed(response->chunk);
    return -1;
}

void tl_llama_response_free(tl_response * response) {
    if (response == nullptr) {
        return;
    }
    complete(response);
    try {
        response->response.reset();
        response->request.reset();
        delete response;
    } catch (...) {
    }
}

tl_socket * tl_llama_socket_open(tl_server * server, const tl_request * request, char * error, size_t error_len) {
    try {
        if (request == nullptr) {
            copy_message("No request was given.", error, error_len);
            return nullptr;
        }
        auto made     = std::make_unique<tl_socket>();
        made->session = server->engine->open_socket(text_of(request->path), text_of(request->query),
                                                    headers_of(request->headers));
        return made.release();
    } catch (const std::exception & failure) {
        copy_message(what_of(failure), error, error_len);
    } catch (...) {
        copy_message("An unknown native failure occurred.", error, error_len);
    }
    return nullptr;
}

bool tl_llama_socket_send(tl_socket * socket, int32_t kind, const char * data, size_t len) {
    try {
        return socket->session->push(kind, data != nullptr ? std::string(data, len) : std::string());
    } catch (...) {
        return false;
    }
}

int32_t tl_llama_socket_next(tl_socket * socket, tl_str * message) {
    *message = no_text;
    try {
        socket->message.clear();
        const int kind = socket->session->next(socket->message);
        if (kind != TL_SOCKET_CLOSED) {
            *message = borrowed(socket->message);
        }
        return kind;
    } catch (...) {
        return TL_SOCKET_CLOSED;
    }
}

void tl_llama_socket_close_input(tl_socket * socket) {
    try {
        socket->session->close_input();
    } catch (...) {
    }
}

void tl_llama_socket_free(tl_socket * socket) {
    try {
        delete socket;
    } catch (...) {
    }
}

void tl_llama_server_close(tl_server * server) {
    try {
        delete server;
    } catch (...) {
    }
}

#ifdef TURBOLLM_TEST_PROBES
int32_t tl_llama_live_servers(void) {
    return turbollm::live_server_count::current();
}

void tl_llama_model_shape(const char * path, tl_model_shape * out) {
    const turbollm::model_shape shape = turbollm::read_model_shape(path);
    *out                              = { shape.known, shape.parameters, shape.moe };
}
#endif
