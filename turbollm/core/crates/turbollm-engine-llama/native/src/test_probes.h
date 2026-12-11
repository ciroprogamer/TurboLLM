#pragma once

// Test builds only (TURBOLLM_TEST_PROBES): native state a test can observe through
// tl_llama_live_servers, and nothing a release build contains.

namespace turbollm {

// Counts the servers that exist. A server's state holds one as its first member, so the count drops only after the
// rest of the server, its model included, has been freed.
class live_server_count {
public:
    live_server_count() noexcept;
    ~live_server_count();

    live_server_count(const live_server_count &)             = delete;
    live_server_count & operator=(const live_server_count &) = delete;

    static int current() noexcept;
};

}  // namespace turbollm
