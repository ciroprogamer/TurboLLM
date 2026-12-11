#include "test_probes.h"

#include <atomic>

namespace turbollm {

namespace {

std::atomic<int> live_servers{ 0 };

}  // namespace

live_server_count::live_server_count() noexcept {
    live_servers.fetch_add(1);
}

live_server_count::~live_server_count() {
    live_servers.fetch_sub(1);
}

int live_server_count::current() noexcept {
    return live_servers.load();
}

}  // namespace turbollm
