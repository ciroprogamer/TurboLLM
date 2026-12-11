// The Vulkan entry points ggml-vulkan calls directly, forwarded to libvulkan.so, which is opened on the first call.
// Every other Vulkan function is reached through vkGetInstanceProcAddr (ggml-vulkan's dynamic dispatcher), so the
// session library has no DT_NEEDED entry for libvulkan.so and needs none of its Vulkan 1.1 symbols, which Android
// only exports from API level 28.
#include <dlfcn.h>
#include <pthread.h>
#include <stdbool.h>
#include <stddef.h>
#include <vulkan/vulkan.h>

static void *         vulkan_library;
static pthread_once_t vulkan_once = PTHREAD_ONCE_INIT;

static void open_vulkan(void) {
    void * library = dlopen("libvulkan.so", RTLD_NOW | RTLD_LOCAL);
    // A Vulkan 1.0 loader (Android 7 and 8) lacks vkGetPhysicalDeviceFeatures2, which ggml-vulkan calls directly; it
    // could not run there anyway, as it needs Vulkan 1.2.
    if (library != NULL && dlsym(library, "vkGetPhysicalDeviceFeatures2") == NULL) {
        dlclose(library);
        library = NULL;
    }
    vulkan_library = library;
}

// Whether libvulkan.so opened: without it ggml-vulkan must not be registered, as its dispatcher would call null pointers.
bool turbollm_vulkan_library_available(void) {
    pthread_once(&vulkan_once, open_vulkan);
    return vulkan_library != NULL;
}

static void * vulkan_symbol(void ** cached, const char * name) {
    void * fn = __atomic_load_n(cached, __ATOMIC_ACQUIRE);
    if (fn == NULL && turbollm_vulkan_library_available()) {
        fn = dlsym(vulkan_library, name);
        __atomic_store_n(cached, fn, __ATOMIC_RELEASE);
    }
    return fn;
}

#define TL_VK_SYMBOL(name) \
    static void * name##_cached; \
    PFN_##name    name##_fn = (PFN_##name) vulkan_symbol(&name##_cached, #name)

VKAPI_ATTR PFN_vkVoidFunction VKAPI_CALL vkGetInstanceProcAddr(VkInstance instance, const char * name) {
    TL_VK_SYMBOL(vkGetInstanceProcAddr);
    return vkGetInstanceProcAddr_fn != NULL ? vkGetInstanceProcAddr_fn(instance, name) : NULL;
}

VKAPI_ATTR PFN_vkVoidFunction VKAPI_CALL vkGetDeviceProcAddr(VkDevice device, const char * name) {
    TL_VK_SYMBOL(vkGetDeviceProcAddr);
    return vkGetDeviceProcAddr_fn != NULL ? vkGetDeviceProcAddr_fn(device, name) : NULL;
}

// Only reached after the backend was registered, which needs the library (turbollm_vulkan_library_available).
VKAPI_ATTR void VKAPI_CALL vkGetPhysicalDeviceFeatures2(VkPhysicalDevice device, VkPhysicalDeviceFeatures2 * features) {
    TL_VK_SYMBOL(vkGetPhysicalDeviceFeatures2);
    if (vkGetPhysicalDeviceFeatures2_fn != NULL) {
        vkGetPhysicalDeviceFeatures2_fn(device, features);
    }
}

VKAPI_ATTR void VKAPI_CALL vkCmdCopyBuffer(VkCommandBuffer command_buffer, VkBuffer source, VkBuffer destination,
                                           uint32_t region_count, const VkBufferCopy * regions) {
    TL_VK_SYMBOL(vkCmdCopyBuffer);
    if (vkCmdCopyBuffer_fn != NULL) {
        vkCmdCopyBuffer_fn(command_buffer, source, destination, region_count, regions);
    }
}
