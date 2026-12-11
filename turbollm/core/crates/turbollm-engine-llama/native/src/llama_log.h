#pragma once

#include <string>
#include <vector>

namespace turbollm {

// Sends llama.cpp's and ggml's log to logcat on Android (tag turbollm-llama, debug lines left out) and to stderr
// elsewhere. Called once, from tl_llama_backend_init.
void route_llama_log();

// While on, those lines also go to llama-server's own log (common_log), as llama-server sends them, so its log file
// holds the whole load.
void copy_llama_log_to_server_log(bool on);

// Hands a finished log line to the load_log_capture of the thread logging it, if any.
void capture_line(int level, const std::string & line);

// While alive, keeps what this thread logs that a load's notes need: the lines that say a GPU was left unused
// (op_offload not used, a device not initialised) and the error lines.
class load_log_capture {
public:
    load_log_capture();
    ~load_log_capture();
    load_log_capture(const load_log_capture &)             = delete;
    load_log_capture & operator=(const load_log_capture &) = delete;

    const std::vector<std::string> & gpu_unused() const noexcept { return gpu_unused_; }
    const std::vector<std::string> & errors() const noexcept { return errors_; }

private:
    std::vector<std::string> gpu_unused_;
    std::vector<std::string> errors_;
    load_log_capture *       outer_;

    friend void capture_line(int level, const std::string & line);
};

}  // namespace turbollm
