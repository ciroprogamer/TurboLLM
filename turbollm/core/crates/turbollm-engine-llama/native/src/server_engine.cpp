#include "server_engine.h"

#include "arg.h"
#include "build-info.h"
#include "common.h"
#include "json.h"
#include "llama.h"
#include "llama_log.h"
#include "log.h"
#include "server-common.h"
#include "server-context.h"
#include "server-http.h"
#include "server-stream.h"

#ifdef TURBOLLM_TEST_PROBES
#    include "test_probes.h"
#endif

#include <algorithm>
#include <atomic>
#include <condition_variable>
#include <deque>
#include <cstdlib>
#include <cstring>
#include <filesystem>
#include <mutex>
#include <optional>
#include <set>
#include <thread>
#include <utility>

#if defined(__ANDROID__)
#    include <unistd.h>
#endif

namespace turbollm {

namespace {

using handler = std::function<server_http_res_ptr(const server_http_req &)>;

// A load that failed after the options were accepted: on a GPU it is tried again on the CPU.
class load_failed : public std::runtime_error {
public:
    using std::runtime_error::runtime_error;
};

// The response llama-server sends for an exception (tools/server/server.cpp, ex_wrapper).
server_http_res_ptr error_response(const std::string & message, error_type type) {
    auto response    = std::make_unique<server_http_res>();
    response->status = 500;
    try {
        const json error_data = format_error_response(message, type);
        response->status      = json_value(error_data, "code", 500);
        response->data        = safe_json_to_str({ { "error", error_data } });
    } catch (const std::exception &) {
        response->data = "Internal Server Error";
    }
    return response;
}

// tools/server/server.cpp, ex_wrapper: a handler never throws out of it.
server_http_res_ptr call_guarded(const handler & handle, const server_http_req & request) {
    std::string message;
    error_type  error;
    try {
        return handle(request);
    } catch (const std::invalid_argument & e) {
        error   = ERROR_TYPE_INVALID_REQUEST;
        message = e.what();
    } catch (const common_json_error & e) {
        error   = ERROR_TYPE_INVALID_REQUEST;
        message = e.what();
    } catch (const std::exception & e) {
        error   = ERROR_TYPE_SERVER;
        message = e.what();
    } catch (...) {
        error   = ERROR_TYPE_SERVER;
        message = "unknown error";
    }
    SRV_WRN("got exception: %s\n", message.c_str());
    return error_response(message, error);
}

// ---- options ----------------------------------------------------------------------------------------------------

// Options refused before llama.cpp parses anything: their handlers exit the process, print and quit, open a file or
// the network, or load every backend to look a device up.
struct early_refusal {
    std::vector<const char *> names;
    const char *              reason;
};

const std::vector<early_refusal> & early_refusals() {
    static const std::vector<early_refusal> refusals = {
        { { "-h", "--help", "--usage", "--completion-bash" }, "it prints llama.cpp's help, which is not available here" },
        { { "--version" }, "it prints the version and exits" },
        { { "-cl", "--cache-list" }, "it lists the download cache and exits" },
        { { "--list-devices" }, "it lists the devices and exits" },
        { { "--log-file" }, "the app chooses where the engine's log goes" },
        { { "--rpc" }, "RPC servers are not available in the app" },
        { { "-dev", "--device" }, "the device follows the app's CPU / Hybrid / GPU mode and GPU API settings" },
        { { "-devd", "--device-draft", "--spec-draft-device" },
          "the draft model's device follows the app's CPU / Hybrid / GPU mode" },
        { { "-m", "--model" }, "the model is the one the app loads" },
    };
    return refusals;
}

std::string refused(const std::string & option, const std::string & reason) {
    return "The llama.cpp option " + option + " cannot be used in the app: " + reason + ".";
}

void refuse_before_parsing(const std::vector<std::string> & args) {
    for (size_t i = 0; i < args.size(); i++) {
        const std::string & arg = args[i];
        for (const early_refusal & refusal : early_refusals()) {
            for (const char * name : refusal.names) {
                if (arg == name) {
                    throw open_error(refused(arg, refusal.reason));
                }
            }
        }
        // "-mmdev none" keeps the projector on the CPU; naming a device would load every backend to find it.
        if ((arg == "-mmdev" || arg == "--mmproj-device") && (i + 1 >= args.size() || args[i + 1] != "none")) {
            throw open_error(refused(arg, "the projector's device follows the app's mode (\"" + arg +
                                              " none\" keeps it on the CPU)"));
        }
    }
}

void parse(const std::vector<std::string> & args, common_params & params) {
    std::vector<std::string> storage;
    storage.reserve(args.size() + 1);
    storage.emplace_back("llama-server");
    storage.insert(storage.end(), args.begin(), args.end());
    std::vector<char *> argv;
    argv.reserve(storage.size() + 1);
    for (std::string & arg : storage) {
        argv.push_back(arg.data());
    }
    argv.push_back(nullptr);
    try {
        common_params_parse_or_throw(static_cast<int>(storage.size()), argv.data(), params, LLAMA_EXAMPLE_SERVER);
    } catch (const std::exception & e) {
        std::string message = e.what();
        // llama.cpp appends the option's usage after a blank line: the first part says what is wrong.
        const size_t usage = message.find("\n\n");
        if (usage != std::string::npos) {
            message.erase(usage);
        }
        while (!message.empty() && (message.back() == '\n' || message.back() == ' ')) {
            message.pop_back();
        }
        throw open_error("llama.cpp refused the options: " + message);
    }
}

bool names_something(const common_params_model & model) {
    return !model.url.empty() || !model.hf_repo.empty() || !model.docker_repo.empty();
}

bool same_split(const float (&a)[128], const float (&b)[128]) {
    return std::equal(std::begin(a), std::end(a), std::begin(b));
}

// What llama.cpp's parser set that the app does not allow: downloads, the network, commands, files written, and the
// device placement, which has one source, the app's mode.
void refuse_after_parsing(const common_params & params, const common_params & defaults) {
    const auto refuse_if = [](bool condition, const char * option, const char * reason) {
        if (condition) {
            throw open_error(refused(option, reason));
        }
    };
    const char * downloads = "the app downloads models itself";
    refuse_if(names_something(params.model), "-hf / -mu / -dr", downloads);
    refuse_if(names_something(params.mmproj), "-hfm / -mmu", downloads);
    refuse_if(names_something(params.speculative.draft.mparams), "-hfd / -mud", downloads);
    refuse_if(params.server_connect, "--connect", "it opens a tunnel to the internet");
    refuse_if(!params.server_tools.empty(), "--tools", "llama-server's built-in tools run commands on the device");
    refuse_if(!params.mcp_servers_config.empty() || !params.mcp_servers_json.empty(), "--mcp-servers-*",
              "the app runs MCP servers itself");
    refuse_if(params.ui_mcp_proxy, "--ui-mcp-proxy", "the web UI's proxy is not served in the app");
    refuse_if(!params.models_dir.empty() || !params.models_preset.empty(), "--models-dir / --models-preset",
              "router mode is not available: the app keeps one model loaded");
    refuse_if(!params.service_sock.empty(), "--service-sock", "router mode is not available");
    refuse_if(!params.public_path.empty(), "--path", "the engine serves no files");
    refuse_if(!params.ssl_file_key.empty() || !params.ssl_file_cert.empty(), "--ssl-*",
              "the app's server handles connections");
    refuse_if(!params.api_keys.empty(), "--api-key", "the app's server checks its own token");
    refuse_if(!params.slot_save_path.empty(), "--slot-save-path", "the engine writes no files");
    refuse_if(!params.speculative.ngram_cache.lookup_cache_dynamic.empty(), "--lookup-cache-dynamic",
              "the engine writes no files");
    refuse_if(!params.path_prompts_log_dir.empty(), "--prompts-log-dir", "the engine writes no files");

    const char * placed = "the app's CPU / Hybrid / GPU mode and its GPU layers setting place the model";
    refuse_if(!params.devices.empty(), "--device", placed);
    refuse_if(params.n_gpu_layers != defaults.n_gpu_layers, "-ngl", placed);
    refuse_if(params.main_gpu != defaults.main_gpu, "-mg", placed);
    refuse_if(params.split_mode != defaults.split_mode, "-sm", placed);
    refuse_if(!same_split(params.tensor_split, defaults.tensor_split), "-ts", placed);
    refuse_if(params.no_op_offload != defaults.no_op_offload, "--op-offload / --no-op-offload", placed);
    refuse_if(!params.speculative.draft.devices.empty(), "--spec-draft-device", placed);
    refuse_if(params.speculative.draft.n_gpu_layers != defaults.speculative.draft.n_gpu_layers, "-ngld", placed);
}

bool is_file(const std::string & path) {
    std::error_code error;
    return std::filesystem::is_regular_file(path, error);
}

// The files llama.cpp opens at load, checked first so a missing one is named.
void check_files(const common_params & params) {
    const auto must_exist = [](const std::string & path, const char * what) {
        if (!path.empty() && !is_file(path)) {
            throw open_error(std::string("The ") + what + " file was not found: " + path);
        }
    };
    must_exist(params.mmproj.path, "projector (--mmproj)");
    must_exist(params.speculative.draft.mparams.path, "draft model (-md)");
    for (const auto & lora : params.lora_adapters) {
        must_exist(lora.path, "LoRA adapter (--lora)");
    }
    for (const auto & vector : params.control_vectors) {
        must_exist(vector.fname, "control vector (--control-vector)");
    }
}

// Where the layers run, applied as llama-server's own options would apply it.
void apply_placement(common_params & params, const placement & place, int32_t gpu_layers) {
    std::vector<ggml_backend_dev_t> devices = { place.device, nullptr };
    if (place.mode == run_mode::cpu) {
        devices = { nullptr };
    }
    // -2 is llama's "all": its -1 is "auto", which lets --fit move layers back to the CPU when the device reports
    // little free memory, as a phone's GPU always does (its memory is the RAM the CPU would use instead)
    const int32_t layers = place.mode == run_mode::gpu ? (gpu_layers < 0 ? -2 : gpu_layers) : 0;

    params.devices       = devices;
    params.n_gpu_layers  = layers;
    params.no_op_offload = place.mode != run_mode::hybrid;

    // with the layers placed here, --fit can only size a context left at 0; for any other it would load the model's
    // metadata once more to measure it, then keep both
    params.fit_params = params.n_ctx == 0;

    auto & draft        = params.speculative.draft;
    draft.devices       = devices;
    draft.n_gpu_layers  = layers;

    if (place.mode == run_mode::cpu) {
        params.mmproj_use_gpu = false;
        params.mmproj_device  = nullptr;
    } else if (params.mmproj_use_gpu) {
        params.mmproj_device = place.device;
    }
}

// llama-server keeps finished prompts in RAM for reuse up to 8 GiB unless --cache-ram says otherwise. A phone runs the
// engine inside the app, beside everything else on it: a few chats, titles and memory requests filled that much would
// have the system kill the app, so on Android the default is a sixteenth of the phone's memory (512 MiB on an 8 GB
// phone), between 256 MiB and llama-server's 8 GiB. --cache-ram still sets it, and other hosts keep llama-server's.
void size_the_prompt_cache_for_the_device(common_params & params) {
#if defined(__ANDROID__)
    if (params.cache_ram_explicit) {
        return;
    }
    const long pages     = sysconf(_SC_PHYS_PAGES);
    const long page_size = sysconf(_SC_PAGE_SIZE);
    if (pages <= 0 || page_size <= 0) {
        return;
    }
    constexpr int64_t floor_mib = 256;
    const int64_t     total_mib = static_cast<int64_t>(pages) * page_size / (1024 * 1024);
    const int64_t     ceiling   = std::max<int64_t>(params.cache_ram_mib, floor_mib);
    const int64_t     limit_mib = std::clamp<int64_t>(total_mib / 16, floor_mib, ceiling);
    SRV_INF("prompt cache: up to %lld MiB of the device's %lld MiB (--cache-ram sets it)\n",
            static_cast<long long>(limit_mib), static_cast<long long>(total_mib));
    params.cache_ram_mib = static_cast<int32_t>(limit_mib);
#else
    (void) params;
#endif
}

// tools/server/server.cpp, server_prepare_params, for a single-model server.
void prepare_like_llama_server(common_params & params) {
    if (params.embedding && params.n_batch > params.n_ubatch) {
        SRV_WRN("embeddings enabled with n_batch (%d) > n_ubatch (%d)\n", params.n_batch, params.n_ubatch);
        SRV_WRN("setting n_batch = n_ubatch = %d to avoid assertion failure\n", params.n_ubatch);
        params.n_batch = params.n_ubatch;
    }
    if (params.n_parallel < 0) {
        SRV_TRC("%s", "n_parallel is set to auto, using n_parallel = 4 and kv_unified = true\n");
        params.n_parallel = 4;
        params.kv_unified = true;
    }
    const bool ctx_pool_auto_sized = params.kv_unified_per_slot > 0 && params.n_ctx == 0 &&
                                     static_cast<uint32_t>(params.fit_params_min_ctx) != UINT32_MAX;
    if (ctx_pool_auto_sized) {
        params.n_ctx = params.n_parallel * params.kv_unified_per_slot;
        SRV_INF("--kv-unified-per-slot: sizing KV pool to n_parallel * kv_unified_per_slot = %d * %d = %d\n",
                params.n_parallel, params.kv_unified_per_slot, params.n_ctx);
    }
    const std::string model_name = params.model.get_name();
    if (params.model_alias.empty() && !model_name.empty()) {
        params.model_alias.insert(model_name);
    }
    if (!params.server_connect_code.empty()) {
        SRV_WRN("%s", "--connect-code is ignored without --connect\n");
        params.server_connect_code.clear();
    }
}

// ---- routes -----------------------------------------------------------------------------------------------------

std::vector<std::string> segments_of(const std::string & path) {
    std::vector<std::string> segments;
    size_t                   start = path.empty() || path[0] != '/' ? 0 : 1;
    while (true) {
        const size_t end = path.find('/', start);
        segments.push_back(path.substr(start, end == std::string::npos ? std::string::npos : end - start));
        if (end == std::string::npos) {
            return segments;
        }
        start = end + 1;
    }
}

int hex_value(char c) {
    if (c >= '0' && c <= '9') {
        return c - '0';
    }
    if (c >= 'a' && c <= 'f') {
        return c - 'a' + 10;
    }
    if (c >= 'A' && c <= 'F') {
        return c - 'A' + 10;
    }
    return -1;
}

// %XX escapes; in a query, '+' is a space too (as cpp-httplib decodes them).
std::string decoded(const std::string & text, bool plus_is_space) {
    std::string out;
    out.reserve(text.size());
    for (size_t i = 0; i < text.size(); i++) {
        const char c = text[i];
        if (c == '%' && i + 2 < text.size()) {
            const int high = hex_value(text[i + 1]);
            const int low  = hex_value(text[i + 2]);
            if (high >= 0 && low >= 0) {
                out.push_back(static_cast<char>(high * 16 + low));
                i += 2;
                continue;
            }
        }
        out.push_back(plus_is_space && c == '+' ? ' ' : c);
    }
    return out;
}

}  // namespace

struct server_engine::route {
    std::string              method;
    std::vector<std::string> segments;
    handler                  handle;

    // The path's parameters when it matches, nothing otherwise.
    std::optional<std::map<std::string, std::string>> match(const std::string &              wanted_method,
                                                            const std::vector<std::string> & wanted) const {
        if (wanted_method != method || wanted.size() != segments.size()) {
            return std::nullopt;
        }
        std::map<std::string, std::string> parameters;
        for (size_t i = 0; i < segments.size(); i++) {
            if (!segments[i].empty() && segments[i][0] == ':') {
                if (wanted[i].empty()) {
                    return std::nullopt;
                }
                parameters[segments[i].substr(1)] = decoded(wanted[i], false);
            } else if (segments[i] != wanted[i]) {
                return std::nullopt;
            }
        }
        return parameters;
    }
};

namespace {

using route = server_engine::route;

// tools/server/server.cpp, server_register_routes and server_register_stream_routes. The realtime WebSocket is
// open_socket's. Left out: the web UI and its files, the CORS and MCP proxies, the built-in tools, the router's
// /models/sse and the Google Cloud compatibility paths.
std::vector<route> llama_server_routes(server_routes & routes) {
    const auto get  = [](const char * path, const handler & handle) { return route{ "GET", segments_of(path), handle }; };
    const auto post = [](const char * path, const handler & handle) { return route{ "POST", segments_of(path), handle }; };
    const auto del  = [](const char * path, const handler & handle) { return route{ "DELETE", segments_of(path), handle }; };
    return {
        get("/health", routes.get_health),
        get("/v1/health", routes.get_health),
        get("/metrics", routes.get_metrics),
        get("/props", routes.get_props),
        post("/props", routes.post_props),
        get("/models", routes.get_models),
        get("/v1/models", routes.get_models),
        post("/completion", routes.post_completions),
        post("/completions", routes.post_completions),
        post("/v1/completions", routes.post_completions_oai),
        post("/chat/completions", routes.post_chat_completions),
        post("/v1/chat/completions", routes.post_chat_completions),
        post("/v1/chat/completions/control", routes.post_control),
        post("/v1/responses", routes.post_responses_oai),
        post("/responses", routes.post_responses_oai),
        post("/v1/audio/transcriptions", routes.post_transcriptions_oai),
        post("/audio/transcriptions", routes.post_transcriptions_oai),
        post("/tts", routes.post_tts),
        post("/v1/audio/speech", routes.post_speech_oai),
        post("/audio/speech", routes.post_speech_oai),
        post("/v1/messages", routes.post_anthropic_messages),
        post("/infill", routes.post_infill),
        post("/embedding", routes.post_embeddings),
        post("/embeddings", routes.post_embeddings),
        post("/v1/embeddings", routes.post_embeddings_oai),
        post("/rerank", routes.post_rerank),
        post("/reranking", routes.post_rerank),
        post("/v1/rerank", routes.post_rerank),
        post("/v1/reranking", routes.post_rerank),
        post("/v1/systemone", routes.post_systemone),
        post("/tokenize", routes.post_tokenize),
        post("/detokenize", routes.post_detokenize),
        post("/apply-template", routes.post_apply_template),
        post("/chat/completions/input_tokens", routes.post_chat_completions_tok),
        post("/v1/chat/completions/input_tokens", routes.post_chat_completions_tok),
        post("/responses/input_tokens", routes.post_responses_tok_oai),
        post("/v1/responses/input_tokens", routes.post_responses_tok_oai),
        post("/v1/messages/count_tokens", routes.post_anthropic_count_tokens),
        get("/lora-adapters", routes.get_lora_adapters),
        post("/lora-adapters", routes.post_lora_adapters),
        get("/slots", routes.get_slots),
        post("/slots/:id_slot", routes.post_slots),
        get("/v1/stream", server_stream_make_get_handler()),
        post("/v1/streams/lookup", server_stream_make_lookup_handler()),
        del("/v1/stream", server_stream_make_delete_handler()),
    };
}

// ---- process-wide state a server changes while it runs ------------------------------------------------------------

// LLAMA_KV_GROW is read whenever a context makes its cache (the fork's docs/android-fork-guide.md, section 4.6),
// which a server also does when it wakes from --sleep-idle-seconds; it is restored when the server closes.
// What an open server changes for the whole process while it is open: llama.cpp's log goes to the
// server's log file (and on to the host log), restored when it closes.
class process_settings {
public:
    explicit process_settings(const std::string & log_path) {
        verbosity_ = common_log_get_verbosity_thold();
        if (!log_path.empty()) {
            common_log_set_file(common_log_main(), log_path.c_str());
            common_log_set_stdo(common_log_main(), false);
            log_file_ = true;
        }
        copy_llama_log_to_server_log(true);
    }

    ~process_settings() {
        copy_llama_log_to_server_log(false);
        if (log_file_) {
            common_log_flush(common_log_main());
            common_log_set_file(common_log_main(), nullptr);
            common_log_set_stdo(common_log_main(), true);
        }
        common_log_set_verbosity_thold(verbosity_);
    }

    process_settings(const process_settings &)             = delete;
    process_settings & operator=(const process_settings &) = delete;

private:
    bool log_file_  = false;
    int  verbosity_ = 0;
};

// LLAMA_KV_GROW, which llama.cpp reads as each KV cache is made (llama-kv-cache.cpp), set for one
// load and restored after it, so the choice does not outlive the load in the process environment.
class kv_growth_for_load {
public:
    explicit kv_growth_for_load(kv_allocation kv) {
        if (kv == kv_allocation::llama_default) {
            return;
        }
        if (const char * before = std::getenv("LLAMA_KV_GROW")) {
            before_ = before;
        }
        setenv("LLAMA_KV_GROW", kv == kv_allocation::grow ? "1" : "0", 1);
        set_ = true;
    }

    ~kv_growth_for_load() {
        if (!set_) {
            return;
        }
        if (before_) {
            setenv("LLAMA_KV_GROW", before_->c_str(), 1);
        } else {
            unsetenv("LLAMA_KV_GROW");
        }
    }

    kv_growth_for_load(const kv_growth_for_load &)             = delete;
    kv_growth_for_load & operator=(const kv_growth_for_load &) = delete;

private:
    bool                       set_ = false;
    std::optional<std::string> before_;
};

// The load's progress across its stages (the model, then the draft, then the projector), never going back.
class load_progress {
public:
    explicit load_progress(const server_engine::progress_report & report) : report_(report) {}

    void on_state(server_state state, const json & payload) {
        if (state != SERVER_STATE_LOADING || !report_) {
            return;
        }
        try {
            const std::vector<std::string> stages = json_value(payload, "stages", std::vector<std::string>());
            const std::string              current = json_value(payload, "current", std::string());
            const float                    value   = json_value(payload, "value", 0.0f);
            const auto                     at      = std::find(stages.begin(), stages.end(), current);
            if (stages.empty() || at == stages.end()) {
                return;
            }
            const float overall =
                (static_cast<float>(at - stages.begin()) + std::clamp(value, 0.0f, 1.0f)) / static_cast<float>(stages.size());
            if (overall > reported_) {
                reported_ = overall;
                report_(overall);
            }
        } catch (const std::exception &) {
            // A payload llama.cpp shaped differently only loses a progress report.
        }
    }

private:
    const server_engine::progress_report & report_;
    float                                  reported_ = -1.0f;
};

std::string joined(const std::vector<std::string> & lines) {
    std::string out;
    for (const std::string & line : lines) {
        out += out.empty() ? line : "\n" + line;
    }
    return out;
}

std::string trimmed(const std::string & line) {
    const size_t first = line.find_first_not_of(' ');
    return first == std::string::npos ? "" : line.substr(first);
}

}  // namespace

struct server_engine::state {
#ifdef TURBOLLM_TEST_PROBES
    live_server_count live;  // first, so the count drops once everything else is freed
#endif
    process_settings  settings;  // restored once the server is freed
    common_params     params;    // server_routes keeps a reference to it
    // Raised when the server closes: the model's decode aborts mid-batch, as the old in-app engine
    // did, instead of finishing a batch nobody reads (server-abort-on-close.patch ends it)
    std::atomic<bool> closing{ false };
    server_context    context;
    std::unique_ptr<server_routes> routes;
    std::vector<route>             table;
    std::string                    api_prefix;
    std::thread                    loop;
    bool                           sessions_started = false;

    explicit state(const std::string & log_path) : settings(log_path) {}

    ~state() {
        if (sessions_started) {
            server_stream_session_manager_stop();
        }
        closing = true;
        context.terminate();
        if (loop.joinable()) {
            loop.join();
        }
        table.clear();
        routes.reset();
    }
};

namespace {

std::unique_ptr<server_engine::state> start(const std::vector<std::string> & args, const open_settings & settings,
                                            placement & place, const server_engine::progress_report & progress) {
    auto  started = std::make_unique<server_engine::state>(settings.log_path);
    auto & params = started->params;

    common_params defaults;
    parse({}, defaults);
    parse(args, params);
    refuse_after_parsing(params, defaults);
    check_files(params);
    params.model.path = settings.model_path;
    // llama-server's model step (server.cpp, server_run_instance): with every download refused it
    // only reads local files, and gives a draft without --spec-type the type its GGUF names
    common_models_handler local_files;
    common_models_handler_apply(local_files, params);
    apply_placement(params, place, settings.gpu_layers);
    size_the_prompt_cache_for_the_device(params);
    prepare_like_llama_server(params);

    started->routes = std::make_unique<server_routes>(params, started->context);
    load_progress loading(progress);
    started->context.set_state_callback([&loading](server_state state, json payload) { loading.on_state(state, payload); });

    bool              loaded = false;
    load_log_capture  captured;
    {
        kv_growth_for_load kv_growth(settings.kv);
        loaded = started->context.load_model(params);
    }
    started->context.set_state_callback([](server_state, json) {});
    if (!loaded) {
        std::string reason = "The model could not be loaded from " + settings.model_path;
        if (!captured.errors().empty()) {
            reason += " (" + trimmed(captured.errors().back()) + ")";
        }
        throw load_failed(reason + ".");
    }
    for (const std::string & line : captured.gpu_unused()) {
        place.notes.push_back("llama.cpp: " + trimmed(line));
    }
    if (place.mode == run_mode::hybrid && !captured.gpu_unused().empty()) {
        place.mode = run_mode::cpu;
    }

    llama_set_abort_callback(
        started->context.get_llama_context(),
        [](void * closing) { return static_cast<std::atomic<bool> *>(closing)->load(); }, &started->closing);
    started->routes->update_meta(started->context);
    started->table      = llama_server_routes(*started->routes);
    started->api_prefix = params.api_prefix;
    server_stream_session_manager_start();
    started->sessions_started = true;
    server_context * context  = &started->context;
    started->loop             = std::thread([context] { context->start_loop(); });
    return started;
}

}  // namespace

std::unique_ptr<server_engine> server_engine::open(const std::vector<std::string> & args,
                                                   const open_settings & settings, const progress_report & progress) {
    refuse_before_parsing(args);
    if (settings.model_path.empty()) {
        throw open_error("No model path was given.");
    }
    if (!is_file(settings.model_path)) {
        throw open_error("The model file was not found: " + settings.model_path);
    }

    placement place = choose_placement(settings.mode, settings.api, settings.model_path);
    std::unique_ptr<state> started;
    try {
        started = start(args, settings, place, progress);
    } catch (const load_failed & failure) {
        if (place.mode == run_mode::cpu) {
            throw open_error(failure.what());
        }
        placement cpu;
        cpu.notes = place.notes;
        std::string reason = failure.what();
        if (!reason.empty() && reason.back() == '.') {
            reason.pop_back();
        }
        cpu.notes.push_back("The GPU could not run it (" + reason + "); running on the CPU.");
        place = std::move(cpu);
        try {
            started = start(args, settings, place, progress);
        } catch (const load_failed & again) {
            throw open_error(again.what());
        }
    }

    std::unique_ptr<server_engine> engine(new server_engine());
    engine->state_ = std::move(started);
    engine->mode_  = place.mode;
    engine->notes_ = joined(place.notes);
    return engine;
}

server_engine::~server_engine() = default;

server_http_res_ptr server_engine::serve(const std::string & wanted_method, server_http_req & request) const {
    std::string         path   = request.path;
    const std::string & prefix = state_->api_prefix;
    if (!prefix.empty()) {
        if (path.compare(0, prefix.size(), prefix) != 0) {
            return error_response("The in-app engine serves no " + path + " (its paths start with " + prefix + ").",
                                  ERROR_TYPE_NOT_FOUND);
        }
        path.erase(0, prefix.size());
    }
    std::string method = wanted_method;
    std::transform(method.begin(), method.end(), method.begin(), [](unsigned char c) { return std::toupper(c); });
    const std::vector<std::string> wanted = segments_of(path);
    for (const route & candidate : state_->table) {
        std::optional<std::map<std::string, std::string>> parameters = candidate.match(method, wanted);
        if (!parameters) {
            continue;
        }
        // Path parameters join the query's, as cpp-httplib gives them to llama-server (tools/server/server-http.cpp).
        for (auto & [name, value] : *parameters) {
            request.params[name] = value;
        }
        return call_guarded(candidate.handle, request);
    }
    return error_response("The in-app engine serves no " + method + " " + request.path +
                              " (llama-server's web UI, tools and proxies are not served in the app).",
                          ERROR_TYPE_NOT_FOUND);
}

namespace {

// The socket llama-server's WebSocket handler reads and writes (server_http_context::ws_conn), with the client's side
// in place of cpp-httplib's: two queues, and the handler on its own thread as cpp-httplib runs it.
class served_socket final : public socket_session, public server_http_context::ws_conn {
public:
    served_socket(const std::string & path, const std::string & query, std::map<std::string, std::string> headers) :
        stop_([this]() { return !is_open(); }),
        request_{ query_parameters(query), std::move(headers), path, query, std::string(), {}, stop_ } {}

    ~served_socket() override {
        close_input();
        if (runner_.joinable()) {
            runner_.join();
        }
    }

    void start(const server_http_context::ws_handler_t & handler) {
        runner_ = std::thread([this, handler]() {
            try {
                handler(request_, *this);
            } catch (...) {
                // llama-server's handlers do not throw; one that did ends the session as a closed socket does
            }
            std::lock_guard<std::mutex> lock(mutex_);
            handler_done_ = true;
            changed_.notify_all();
        });
    }

    // ---- the handler's side (ws_conn) ----

    int read(std::string & message) override {
        std::unique_lock<std::mutex> lock(mutex_);
        changed_.wait(lock, [this]() { return !inbound_.empty() || input_closed_ || closed_; });
        if (inbound_.empty()) {
            return closed;
        }
        message = std::move(inbound_.front().second);
        const int kind = inbound_.front().first;
        inbound_.pop_front();
        return kind;
    }

    bool send(const std::string & message) override { return post(text, message); }

    bool send_binary(const std::string & message) override { return post(binary, message); }

    bool is_open() const override {
        std::lock_guard<std::mutex> lock(mutex_);
        return !input_closed_ && !closed_;
    }

    void close() override {
        std::lock_guard<std::mutex> lock(mutex_);
        closed_ = true;
        changed_.notify_all();
    }

    // ---- the client's side (socket_session) ----

    bool push(int kind, std::string message) override {
        std::lock_guard<std::mutex> lock(mutex_);
        if (input_closed_ || closed_ || handler_done_ || (kind != text && kind != binary)) {
            return false;
        }
        inbound_.emplace_back(kind, std::move(message));
        changed_.notify_all();
        return true;
    }

    int next(std::string & message) override {
        std::unique_lock<std::mutex> lock(mutex_);
        changed_.wait(lock, [this]() { return !outbound_.empty() || input_closed_ || closed_ || handler_done_; });
        if (outbound_.empty() || input_closed_) {  // nobody reads what is left once the client is gone
            return closed;
        }
        message = std::move(outbound_.front().second);
        const int kind = outbound_.front().first;
        outbound_.pop_front();
        return kind;
    }

    void close_input() override {
        std::lock_guard<std::mutex> lock(mutex_);
        input_closed_ = true;
        changed_.notify_all();
    }

private:
    bool post(int kind, const std::string & message) {
        std::lock_guard<std::mutex> lock(mutex_);
        if (input_closed_ || closed_) {
            return false;
        }
        outbound_.emplace_back(kind, message);
        changed_.notify_all();
        return true;
    }

    const std::function<bool()>                    stop_;
    server_http_req                                request_;
    mutable std::mutex                             mutex_;
    std::condition_variable                        changed_;
    std::deque<std::pair<int, std::string>>        inbound_;
    std::deque<std::pair<int, std::string>>        outbound_;
    bool                                           input_closed_ = false;
    bool                                           closed_       = false;
    bool                                           handler_done_ = false;
    std::thread                                    runner_;  // last: joined before the rest is freed
};

}  // namespace

std::unique_ptr<socket_session> server_engine::open_socket(const std::string & wanted_path, const std::string & query,
                                                           std::map<std::string, std::string> headers) const {
    std::string         path   = wanted_path;
    const std::string & prefix = state_->api_prefix;
    if (!prefix.empty() && path.compare(0, prefix.size(), prefix) == 0) {
        path.erase(0, prefix.size());
    }
    // tools/server/server.cpp: ctx_http.ws("/v1/realtime", routes.ws_realtime), its one WebSocket
    if (segments_of(path) != segments_of("/v1/realtime") || !state_->routes->ws_realtime) {
        throw open_error("The in-app engine has no WebSocket at " + wanted_path + " (it serves /v1/realtime).");
    }
    auto session = std::make_unique<served_socket>(wanted_path, query, std::move(headers));
    session->start(state_->routes->ws_realtime);
    return session;
}

const std::string & llama_server_usage() {
    // The text of llama.cpp's llama_print_build_info and common_params_print_usage (arg.cpp), which print to stdout
    // and stderr: the same parser, options, sections and order, so a reader of llama-server's own --help reads it.
    static const std::string usage = [] {
        common_params         params;
        common_params_context context = common_params_parser_init(params, LLAMA_EXAMPLE_SERVER);
        std::string           text = string_format("version: %s (build %d, commit %s)\nbuilt with %s for %s\n\n",
                                                   llama_version(), llama_build_number(), llama_commit(),
                                                   llama_compiler(), llama_build_target());
        std::vector<const common_arg *> sections[4];  // common, sampling, speculative, example-specific
        for (common_arg & option : context.options) {  // in_example is not const
            const size_t section = option.is_sampling            ? 1 :
                                   option.is_spec                ? 2 :
                                   option.in_example(context.ex) ? 3 :
                                                                   0;
            sections[section].push_back(&option);
        }
        const char * headers[4] = { "common params", "sampling params", "speculative params",
                                    "example-specific params" };
        bool first = true;
        for (size_t i = 0; i < 4; i++) {
            if (sections[i].empty()) {
                continue;
            }
            text += string_format("%s----- %s -----\n\n", first ? "" : "\n\n", headers[i]);
            first = false;
            for (const common_arg * option : sections[i]) {
                text += option->to_string();
            }
        }
        return text;
    }();
    return usage;
}

std::map<std::string, std::string> query_parameters(const std::string & query) {
    std::map<std::string, std::string> parameters;
    size_t                             start = 0;
    while (start <= query.size() && !query.empty()) {
        const size_t      end  = query.find('&', start);
        const std::string pair = query.substr(start, end == std::string::npos ? std::string::npos : end - start);
        if (!pair.empty()) {
            const size_t equals = pair.find('=');
            const std::string key = decoded(pair.substr(0, equals), true);
            parameters[key]       = equals == std::string::npos ? "" : decoded(pair.substr(equals + 1), true);
        }
        if (end == std::string::npos) {
            break;
        }
        start = end + 1;
    }
    return parameters;
}

}  // namespace turbollm
