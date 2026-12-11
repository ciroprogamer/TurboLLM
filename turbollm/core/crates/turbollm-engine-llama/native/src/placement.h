#pragma once

#include "ggml-backend.h"

#include <cstdint>
#include <string>
#include <vector>

namespace turbollm {

// Where a model's layers run (the llama.cpp fork's docs/android-fork-guide.md, section 4.5).
enum class run_mode { automatic, cpu, hybrid, gpu };
enum class gpu_api { automatic, opencl, vulkan };

struct placement {
    run_mode                 mode   = run_mode::cpu;  // never automatic
    ggml_backend_dev_t       device = nullptr;        // null on the CPU
    std::vector<std::string> notes;
};

// What Auto weighs on a Mali GPU reached through OpenCL, read from the model's GGUF header (every split's) before a load.
struct model_shape {
    bool     known      = false;  // the header could be read
    uint64_t parameters = 0;      // the elements of every tensor
    bool     moe        = false;  // layers of experts
};

model_shape read_model_shape(const std::string & model_path);

// What a speculative draft's GGUF header says, read before the target's context is made: the draft's block sets how
// many tokens the target must be able to take back.
struct draft_shape {
    bool        known = false;  // the header could be read
    std::string architecture;   // "dflash" for every DFlash-family draft (DFlash, DFlash2, DSpark, LiliCorr)
    std::string name;           // general.name, empty if the header has none
    uint32_t    block_size = 0; // dflash.block_size, 0 if absent
};

draft_shape read_draft_shape(const std::string & draft_path);

// Resolves `wanted` to a device. Registers a GPU backend the first time a load can use it, so a model loaded on the
// CPU never starts a GPU driver, and Auto starts only OpenCL. A GPU mode without a GPU resolves to the CPU, with a note.
// Auto follows the fork guide's policy (section 4.5): on a Mali GPU on OpenCL, all layers on the GPU for dense models
// from about 1B parameters, the hybrid for smaller ones and for MoE models; the CPU anywhere else.
placement choose_placement(run_mode wanted, gpu_api api, const std::string & model_path);

// "OpenCL Mali-G715": the backend and the device's description.
std::string device_label(ggml_backend_dev_t device);

}  // namespace turbollm
