#include "placement.h"

#include "gguf.h"
#include "llama.h"

#ifdef TURBOLLM_GPU_BACKENDS
#    include "ggml-opencl.h"
#    include "ggml-vulkan.h"
#endif

#include <algorithm>
#include <cstdio>
#include <cstdlib>
#include <cstring>
#include <memory>
#include <mutex>

#ifdef TURBOLLM_GPU_BACKENDS
extern "C" bool turbollm_vulkan_library_available(void);
#endif
#ifdef TURBOLLM_OPENCL_ADRENO
// The Adreno build of ggml-opencl, its symbols renamed (native/CMakeLists.txt, add_adreno_opencl_build).
extern "C" ggml_backend_reg_t tl_adreno_ggml_backend_opencl_reg(void);
extern "C" int                turbollm_opencl_offers_adreno(void);
#endif

namespace turbollm {

namespace {

// "About 1B parameters" (the fork guide, section 4.5): Gemma 3 1B has just under 1.0B, LFM2-700M about 0.74B.
constexpr uint64_t all_layers_on_the_gpu_from = 900'000'000;

// ggml's registry registers only the CPU backend in this build (native/CMakeLists.txt, llama_gpu_args). Each GPU
// backend is registered the first time a load can use it: Auto uses only a Mali GPU reached through OpenCL, so it never
// starts Vulkan.
// Set once the Adreno build of ggml-opencl is the registered one, before any load can find its device.
bool opencl_runs_adreno_kernels = false;

#ifdef TURBOLLM_GPU_BACKENDS
// Which build of ggml-opencl to register: the Adreno one where this variant carries it and the driver offers an Adreno
// GPU, the generic one anywhere else. TURBOLLM_OPENCL_FLAVOUR=adreno|generic overrides the choice, for measuring one
// against the other; the Adreno build refuses a GPU that is not an Adreno, which then leaves no GPU.
ggml_backend_reg_t opencl_registry() {
#    ifdef TURBOLLM_OPENCL_ADRENO
    const char * flavour = std::getenv("TURBOLLM_OPENCL_FLAVOUR");
    const bool   adreno  = flavour != nullptr && *flavour != '\0' ? std::strcmp(flavour, "adreno") == 0 :
                                                                    turbollm_opencl_offers_adreno() != 0;
    if (adreno) {
        opencl_runs_adreno_kernels = true;
        return tl_adreno_ggml_backend_opencl_reg();
    }
#    endif
    return ggml_backend_opencl_reg();
}
#endif

void register_opencl() {
#ifdef TURBOLLM_GPU_BACKENDS
    static std::once_flag registered;
    std::call_once(registered, [] {
        if (std::getenv("TURBOLLM_DISABLE_OPENCL") == nullptr) {
            if (ggml_backend_reg_t opencl = opencl_registry()) {
                ggml_backend_register(opencl);
            }
        }
    });
#endif
}

void register_vulkan() {
#ifdef TURBOLLM_GPU_BACKENDS
    static std::once_flag registered;
    std::call_once(registered, [] {
        if (turbollm_vulkan_library_available() && std::getenv("GGML_DISABLE_VULKAN") == nullptr) {
            if (ggml_backend_reg_t vulkan = ggml_backend_vk_reg()) {
                ggml_backend_register(vulkan);
            }
        }
    });
#endif
}

void register_gpu_backends(run_mode wanted, gpu_api api) {
    if (api != gpu_api::vulkan) {
        register_opencl();
    }
    if (wanted != run_mode::automatic && api != gpu_api::opencl) {
        register_vulkan();
    }
}

const char * backend_name(ggml_backend_dev_t device) {
    ggml_backend_reg_t reg = ggml_backend_dev_backend_reg(device);
    return reg != nullptr ? ggml_backend_reg_name(reg) : "";
}

const char * api_name(gpu_api api) {
    switch (api) {
        case gpu_api::opencl:
            return "OpenCL";
        case gpu_api::vulkan:
            return "Vulkan";
        case gpu_api::automatic:
            break;
    }
    return "";
}

bool is_gpu(ggml_backend_dev_t device) {
    const enum ggml_backend_dev_type type = ggml_backend_dev_type(device);
    return type == GGML_BACKEND_DEVICE_TYPE_GPU || type == GGML_BACKEND_DEVICE_TYPE_IGPU;
}

// The automatic choice is llama's: an integrated GPU OpenCL offers is taken from OpenCL, also where Vulkan offers it.
ggml_backend_dev_t find_gpu(gpu_api api) {
    if (api == gpu_api::automatic) {
        return llama_default_gpu_device();
    }
    for (size_t i = 0; i < ggml_backend_dev_count(); i++) {
        ggml_backend_dev_t device = ggml_backend_dev_get(i);
        if (is_gpu(device) && std::strcmp(backend_name(device), api_name(api)) == 0) {
            return device;
        }
    }
    return nullptr;
}

bool is_mali_on_opencl(ggml_backend_dev_t device) {
    const char * description = ggml_backend_dev_description(device);
    const char * name        = ggml_backend_dev_name(device);
    const bool   mali        = (description != nullptr && std::strstr(description, "Mali") != nullptr) ||
                      (name != nullptr && std::strstr(name, "Mali") != nullptr);
    return mali && std::strcmp(backend_name(device), "OpenCL") == 0;
}

using gguf_ptr = std::unique_ptr<gguf_context, decltype(&gguf_free)>;

gguf_ptr open_header(const std::string & path) {
    return gguf_ptr(gguf_init_from_file(path.c_str(), { /* no_alloc */ true, /* ctx */ nullptr }), gguf_free);
}

uint64_t parameters_in(const gguf_context * header) {
    uint64_t parameters = 0;
    for (int64_t i = 0; i < gguf_get_n_tensors(header); i++) {
        const ggml_type type = gguf_get_tensor_type(header, i);
        parameters += gguf_get_tensor_size(header, i) / ggml_type_size(type) * ggml_blck_size(type);
    }
    return parameters;
}

uint32_t unsigned_value(const gguf_context * header, const std::string & key) {
    const int64_t id = gguf_find_key(header, key.c_str());
    if (id < 0) {
        return 0;
    }
    switch (gguf_get_kv_type(header, id)) {
        case GGUF_TYPE_UINT16:
            return gguf_get_val_u16(header, id);
        case GGUF_TYPE_UINT32:
            return gguf_get_val_u32(header, id);
        case GGUF_TYPE_INT32:
            return static_cast<uint32_t>(std::max(gguf_get_val_i32(header, id), 0));
        default:
            return 0;
    }
}

std::string string_value(const gguf_context * header, const char * key) {
    const int64_t id = gguf_find_key(header, key);
    return id >= 0 && gguf_get_kv_type(header, id) == GGUF_TYPE_STRING ? gguf_get_val_str(header, id) : "";
}

// "1.7B", "596M".
std::string size_label(uint64_t parameters) {
    char label[32];
    if (parameters >= 1'000'000'000) {
        std::snprintf(label, sizeof(label), "%.1fB", static_cast<double>(parameters) / 1e9);
    } else {
        std::snprintf(label, sizeof(label), "%lluM", static_cast<unsigned long long>(parameters / 1'000'000));
    }
    return label;
}

placement on_cpu(std::string note) {
    placement cpu;
    cpu.notes.push_back(std::move(note));
    return cpu;
}

// On a Mali GPU on OpenCL: all layers on the GPU, where dense models from about 1B parameters generate fastest and
// at the least energy per token, or the hybrid, for smaller models, MoE models and a header that cannot be read.
placement on_mali(ggml_backend_dev_t device, const std::string & label, const std::string & model_path) {
    const model_shape shape = read_model_shape(model_path);
    if (!shape.known) {
        return { run_mode::hybrid, device, { "Auto: hybrid on " + label + " (the model's header could not be read)." } };
    }
    const std::string size = size_label(shape.parameters);
    if (shape.moe) {
        return { run_mode::hybrid, device,
                 { "Auto: hybrid on " + label + ": a MoE model (" + size + "), which generates faster on the CPU." } };
    }
    if (shape.parameters < all_layers_on_the_gpu_from) {
        return { run_mode::hybrid, device,
                 { "Auto: hybrid on " + label + ": a " + size +
                   " model; all layers go on the GPU for models from about 1B parameters." } };
    }
    return { run_mode::gpu, device, { "Auto: all layers on " + label + ": a " + size + " model." } };
}

}  // namespace

model_shape read_model_shape(const std::string & model_path) {
    const gguf_ptr first = open_header(model_path);
    if (!first) {
        return {};
    }
    model_shape shape;
    shape.known                = true;
    shape.parameters           = parameters_in(first.get());
    const std::string arch     = string_value(first.get(), "general.architecture");
    shape.moe                  = !arch.empty() && unsigned_value(first.get(), arch + ".expert_count") > 1;
    const uint32_t split_count = unsigned_value(first.get(), "split.count");
    if (split_count > 1) {
        char prefix[4096];
        if (llama_split_prefix(prefix, sizeof(prefix), model_path.c_str(), 0, static_cast<int32_t>(split_count)) <= 0) {
            return {};
        }
        for (uint32_t split = 1; split < split_count; split++) {
            char path[4096];
            llama_split_path(path, sizeof(path), prefix, static_cast<int32_t>(split), static_cast<int32_t>(split_count));
            const gguf_ptr header = open_header(path);
            if (!header) {
                return {};
            }
            shape.parameters += parameters_in(header.get());
        }
    }
    return shape;
}

draft_shape read_draft_shape(const std::string & draft_path) {
    const gguf_ptr header = open_header(draft_path);
    if (!header) {
        return {};
    }
    draft_shape shape;
    shape.known        = true;
    shape.architecture = string_value(header.get(), "general.architecture");
    shape.name         = string_value(header.get(), "general.name");
    shape.block_size   = unsigned_value(header.get(), shape.architecture + ".block_size");
    return shape;
}

std::string device_label(ggml_backend_dev_t device) {
    const char * description = ggml_backend_dev_description(device);
    std::string  label       = backend_name(device);
    if (description != nullptr && *description != '\0') {
        label += std::string(" ") + description;
    }
    if (opencl_runs_adreno_kernels && std::strcmp(backend_name(device), "OpenCL") == 0) {
        label += " (Adreno kernels)";
    }
    return label;
}

placement choose_placement(run_mode wanted, gpu_api api, const std::string & model_path) {
    if (wanted == run_mode::cpu) {
        return on_cpu("Running on the CPU, as the settings ask.");
    }
    register_gpu_backends(wanted, api);
    ggml_backend_dev_t device = find_gpu(api);
    if (device == nullptr) {
        const std::string which = api == gpu_api::automatic ? "llama.cpp can use" : std::string("on ") + api_name(api);
        return on_cpu("No GPU " + which + " was found; running on the CPU.");
    }
    const std::string label = device_label(device);
    if (wanted == run_mode::automatic) {
        if (!is_mali_on_opencl(device)) {
            return on_cpu("Auto: running on the CPU. The GPU is chosen on its own only for a Mali GPU on OpenCL; found " +
                          label + ". Pick Hybrid or GPU to use it.");
        }
        return on_mali(device, label, model_path);
    }
    placement chosen{ wanted, device, {} };
    if (wanted == run_mode::hybrid) {
        chosen.notes.push_back("Hybrid on " + label + ": layers on the CPU, prompt batches on the GPU.");
    } else {
        chosen.notes.push_back("Layers on the GPU: " + label + ".");
    }
    return chosen;
}

}  // namespace turbollm
