#include "llama_log.h"

#include "llama.h"
#include "log.h"

#include <atomic>
#include <cstdio>
#include <cstring>

#ifdef __ANDROID__
#    include <android/log.h>
#endif

namespace turbollm {

namespace {

thread_local load_log_capture * capture       = nullptr;
thread_local std::string        pending_line;
thread_local ggml_log_level     pending_level = GGML_LOG_LEVEL_INFO;
std::atomic<bool>               to_server_log{ false };

bool says_gpu_unused(const std::string & line) {
    return line.find("op_offload is not used") != std::string::npos ||
           line.find("not initialising") != std::string::npos;
}

void emit(ggml_log_level level, const std::string & line) {
    capture_line(level, line);
    if (to_server_log.load(std::memory_order_relaxed)) {
        common_log_default_callback(level, (line + "\n").c_str(), nullptr);
    }
#ifdef __ANDROID__
    int priority = ANDROID_LOG_INFO;
    switch (level) {
        case GGML_LOG_LEVEL_ERROR:
            priority = ANDROID_LOG_ERROR;
            break;
        case GGML_LOG_LEVEL_WARN:
            priority = ANDROID_LOG_WARN;
            break;
        case GGML_LOG_LEVEL_DEBUG:
            return;
        default:
            break;
    }
    __android_log_write(priority, "turbollm-llama", line.c_str());
#else
    if (level == GGML_LOG_LEVEL_DEBUG || to_server_log.load(std::memory_order_relaxed)) {
        return;
    }
    std::fputs((line + "\n").c_str(), stderr);
#endif
}

// ggml hands over pieces of a line (GGML_LOG_LEVEL_CONT continues the previous one); a line is sent once it ends.
void on_log(ggml_log_level level, const char * text, void *) {
    if (text == nullptr) {
        return;
    }
    if (level != GGML_LOG_LEVEL_CONT) {
        pending_level = level;
    }
    pending_line += text;
    size_t end;
    while ((end = pending_line.find('\n')) != std::string::npos) {
        emit(pending_level, pending_line.substr(0, end));
        pending_line.erase(0, end + 1);
    }
}

}  // namespace

void capture_line(int level, const std::string & line) {
    if (capture == nullptr) {
        return;
    }
    if (says_gpu_unused(line)) {
        capture->gpu_unused_.push_back(line);
    }
    if (level == GGML_LOG_LEVEL_ERROR && capture->errors_.size() < 8) {
        capture->errors_.push_back(line);
    }
}

void route_llama_log() {
    llama_log_set(on_log, nullptr);
}

void copy_llama_log_to_server_log(bool on) {
    to_server_log.store(on, std::memory_order_relaxed);
}

load_log_capture::load_log_capture() : outer_(capture) {
    capture = this;
}

load_log_capture::~load_log_capture() {
    capture = outer_;
}

}  // namespace turbollm
