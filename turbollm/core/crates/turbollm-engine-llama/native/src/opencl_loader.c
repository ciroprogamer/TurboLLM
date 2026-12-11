// The OpenCL calls of ggml-opencl, forwarded to the vendor's libOpenCL.so, which is opened on the first call. The
// session library has no DT_NEEDED entry for it, so it also loads on phones without OpenCL (or whose OpenCL library apps
// may not open): there every call fails, and the OpenCL backend offers no device.
// The forwards below are the functions ggml-opencl calls, with the prototypes of OpenCL-Headers' CL/cl.h.
#define CL_TARGET_OPENCL_VERSION 300
#define CL_USE_DEPRECATED_OPENCL_1_2_APIS
#include <CL/cl.h>
#include <CL/cl_ext.h>
#include <dlfcn.h>
#include <pthread.h>
#include <stddef.h>
#include <string.h>

static void *         opencl_library;
static pthread_once_t opencl_once = PTHREAD_ONCE_INIT;

static void open_opencl(void) {
    // Pixel phones with an Adreno GPU ship it under the second name.
    static const char * const names[] = { "libOpenCL.so", "libOpenCL-pixel.so" };
    for (size_t i = 0; i < sizeof(names) / sizeof(names[0]) && opencl_library == NULL; i++) {
        opencl_library = dlopen(names[i], RTLD_NOW | RTLD_LOCAL);
    }
}

static void * opencl_symbol(const char * name) {
    pthread_once(&opencl_once, open_opencl);
    return opencl_library != NULL ? dlsym(opencl_library, name) : NULL;
}

#define TL_CL_FORWARD(ret, name, params, args, fail)                       \
    ret CL_API_CALL name params {                                          \
        static __typeof__(&name) cached;                                   \
        __typeof__(&name) fn = __atomic_load_n(&cached, __ATOMIC_ACQUIRE); \
        if (fn == NULL) {                                                  \
            fn = (__typeof__(&name)) opencl_symbol(#name);                 \
            if (fn == NULL) fail                                           \
            __atomic_store_n(&cached, fn, __ATOMIC_RELEASE);               \
        }                                                                  \
        return fn args;                                                    \
    }

TL_CL_FORWARD(cl_int, clBuildProgram, (cl_program program, cl_uint num_devices, const cl_device_id * device_list, const char * options, void (CL_CALLBACK * pfn_notify)(cl_program program, void * user_data), void * user_data), (program, num_devices, device_list, options, pfn_notify, user_data), { return CL_INVALID_OPERATION; })
TL_CL_FORWARD(cl_mem, clCreateBuffer, (cl_context context, cl_mem_flags flags, size_t size, void * host_ptr, cl_int * errcode_ret), (context, flags, size, host_ptr, errcode_ret), { if (errcode_ret != NULL) { *errcode_ret = CL_INVALID_OPERATION; } return NULL; })
TL_CL_FORWARD(cl_mem, clCreateBufferWithProperties, (cl_context context, const cl_mem_properties * properties, cl_mem_flags flags, size_t size, void * host_ptr, cl_int * errcode_ret), (context, properties, flags, size, host_ptr, errcode_ret), { if (errcode_ret != NULL) { *errcode_ret = CL_INVALID_OPERATION; } return NULL; })
TL_CL_FORWARD(cl_command_queue, clCreateCommandQueue, (cl_context context, cl_device_id device, cl_command_queue_properties properties, cl_int * errcode_ret), (context, device, properties, errcode_ret), { if (errcode_ret != NULL) { *errcode_ret = CL_INVALID_OPERATION; } return NULL; })
TL_CL_FORWARD(cl_command_queue, clCreateCommandQueueWithProperties, (cl_context context, cl_device_id device, const cl_queue_properties * properties, cl_int * errcode_ret), (context, device, properties, errcode_ret), { if (errcode_ret != NULL) { *errcode_ret = CL_INVALID_OPERATION; } return NULL; })
TL_CL_FORWARD(cl_context, clCreateContext, (const cl_context_properties * properties, cl_uint num_devices, const cl_device_id * devices, void (CL_CALLBACK * pfn_notify)(const char * errinfo, const void * private_info, size_t cb, void * user_data), void * user_data, cl_int * errcode_ret), (properties, num_devices, devices, pfn_notify, user_data, errcode_ret), { if (errcode_ret != NULL) { *errcode_ret = CL_INVALID_OPERATION; } return NULL; })
TL_CL_FORWARD(cl_mem, clCreateImage, (cl_context context, cl_mem_flags flags, const cl_image_format * image_format, const cl_image_desc * image_desc, void * host_ptr, cl_int * errcode_ret), (context, flags, image_format, image_desc, host_ptr, errcode_ret), { if (errcode_ret != NULL) { *errcode_ret = CL_INVALID_OPERATION; } return NULL; })
TL_CL_FORWARD(cl_kernel, clCreateKernel, (cl_program program, const char * kernel_name, cl_int * errcode_ret), (program, kernel_name, errcode_ret), { if (errcode_ret != NULL) { *errcode_ret = CL_INVALID_OPERATION; } return NULL; })
TL_CL_FORWARD(cl_program, clCreateProgramWithBinary, (cl_context context, cl_uint num_devices, const cl_device_id * device_list, const size_t * lengths, const unsigned char ** binaries, cl_int * binary_status, cl_int * errcode_ret), (context, num_devices, device_list, lengths, binaries, binary_status, errcode_ret), { if (errcode_ret != NULL) { *errcode_ret = CL_INVALID_OPERATION; } return NULL; })
TL_CL_FORWARD(cl_program, clCreateProgramWithSource, (cl_context context, cl_uint count, const char ** strings, const size_t * lengths, cl_int * errcode_ret), (context, count, strings, lengths, errcode_ret), { if (errcode_ret != NULL) { *errcode_ret = CL_INVALID_OPERATION; } return NULL; })
TL_CL_FORWARD(cl_mem, clCreateSubBuffer, (cl_mem buffer, cl_mem_flags flags, cl_buffer_create_type buffer_create_type, const void * buffer_create_info, cl_int * errcode_ret), (buffer, flags, buffer_create_type, buffer_create_info, errcode_ret), { if (errcode_ret != NULL) { *errcode_ret = CL_INVALID_OPERATION; } return NULL; })
TL_CL_FORWARD(cl_int, clEnqueueBarrierWithWaitList, (cl_command_queue command_queue, cl_uint num_events_in_wait_list, const cl_event * event_wait_list, cl_event * event), (command_queue, num_events_in_wait_list, event_wait_list, event), { return CL_INVALID_OPERATION; })
TL_CL_FORWARD(cl_int, clEnqueueCopyBuffer, (cl_command_queue command_queue, cl_mem src_buffer, cl_mem dst_buffer, size_t src_offset, size_t dst_offset, size_t size, cl_uint num_events_in_wait_list, const cl_event * event_wait_list, cl_event * event), (command_queue, src_buffer, dst_buffer, src_offset, dst_offset, size, num_events_in_wait_list, event_wait_list, event), { return CL_INVALID_OPERATION; })
TL_CL_FORWARD(cl_int, clEnqueueFillBuffer, (cl_command_queue command_queue, cl_mem buffer, const void * pattern, size_t pattern_size, size_t offset, size_t size, cl_uint num_events_in_wait_list, const cl_event * event_wait_list, cl_event * event), (command_queue, buffer, pattern, pattern_size, offset, size, num_events_in_wait_list, event_wait_list, event), { return CL_INVALID_OPERATION; })
TL_CL_FORWARD(void *, clEnqueueMapBuffer, (cl_command_queue command_queue, cl_mem buffer, cl_bool blocking_map, cl_map_flags map_flags, size_t offset, size_t size, cl_uint num_events_in_wait_list, const cl_event * event_wait_list, cl_event * event, cl_int * errcode_ret), (command_queue, buffer, blocking_map, map_flags, offset, size, num_events_in_wait_list, event_wait_list, event, errcode_ret), { if (errcode_ret != NULL) { *errcode_ret = CL_INVALID_OPERATION; } return NULL; })
TL_CL_FORWARD(cl_int, clEnqueueMarkerWithWaitList, (cl_command_queue command_queue, cl_uint num_events_in_wait_list, const cl_event * event_wait_list, cl_event * event), (command_queue, num_events_in_wait_list, event_wait_list, event), { return CL_INVALID_OPERATION; })
TL_CL_FORWARD(cl_int, clEnqueueNDRangeKernel, (cl_command_queue command_queue, cl_kernel kernel, cl_uint work_dim, const size_t * global_work_offset, const size_t * global_work_size, const size_t * local_work_size, cl_uint num_events_in_wait_list, const cl_event * event_wait_list, cl_event * event), (command_queue, kernel, work_dim, global_work_offset, global_work_size, local_work_size, num_events_in_wait_list, event_wait_list, event), { return CL_INVALID_OPERATION; })
TL_CL_FORWARD(cl_int, clEnqueueReadBuffer, (cl_command_queue command_queue, cl_mem buffer, cl_bool blocking_read, size_t offset, size_t size, void * ptr, cl_uint num_events_in_wait_list, const cl_event * event_wait_list, cl_event * event), (command_queue, buffer, blocking_read, offset, size, ptr, num_events_in_wait_list, event_wait_list, event), { return CL_INVALID_OPERATION; })
TL_CL_FORWARD(cl_int, clEnqueueUnmapMemObject, (cl_command_queue command_queue, cl_mem memobj, void * mapped_ptr, cl_uint num_events_in_wait_list, const cl_event * event_wait_list, cl_event * event), (command_queue, memobj, mapped_ptr, num_events_in_wait_list, event_wait_list, event), { return CL_INVALID_OPERATION; })
TL_CL_FORWARD(cl_int, clEnqueueWriteBuffer, (cl_command_queue command_queue, cl_mem buffer, cl_bool blocking_write, size_t offset, size_t size, const void * ptr, cl_uint num_events_in_wait_list, const cl_event * event_wait_list, cl_event * event), (command_queue, buffer, blocking_write, offset, size, ptr, num_events_in_wait_list, event_wait_list, event), { return CL_INVALID_OPERATION; })
TL_CL_FORWARD(cl_int, clFinish, (cl_command_queue command_queue), (command_queue), { return CL_INVALID_OPERATION; })
TL_CL_FORWARD(cl_int, clFlush, (cl_command_queue command_queue), (command_queue), { return CL_INVALID_OPERATION; })
TL_CL_FORWARD(cl_int, clGetDeviceIDs, (cl_platform_id platform, cl_device_type device_type, cl_uint num_entries, cl_device_id * devices, cl_uint * num_devices), (platform, device_type, num_entries, devices, num_devices), { return CL_INVALID_OPERATION; })
TL_CL_FORWARD(cl_int, clGetDeviceInfo, (cl_device_id device, cl_device_info param_name, size_t param_value_size, void * param_value, size_t * param_value_size_ret), (device, param_name, param_value_size, param_value, param_value_size_ret), { return CL_INVALID_OPERATION; })
TL_CL_FORWARD(cl_int, clGetEventProfilingInfo, (cl_event event, cl_profiling_info param_name, size_t param_value_size, void * param_value, size_t * param_value_size_ret), (event, param_name, param_value_size, param_value, param_value_size_ret), { return CL_INVALID_OPERATION; })
TL_CL_FORWARD(cl_int, clGetKernelInfo, (cl_kernel kernel, cl_kernel_info param_name, size_t param_value_size, void * param_value, size_t * param_value_size_ret), (kernel, param_name, param_value_size, param_value, param_value_size_ret), { return CL_INVALID_OPERATION; })
TL_CL_FORWARD(cl_int, clGetKernelSubGroupInfo, (cl_kernel kernel, cl_device_id device, cl_kernel_sub_group_info param_name, size_t input_value_size, const void* input_value, size_t param_value_size, void* param_value, size_t* param_value_size_ret), (kernel, device, param_name, input_value_size, input_value, param_value_size, param_value, param_value_size_ret), { return CL_INVALID_OPERATION; })
TL_CL_FORWARD(cl_int, clGetKernelWorkGroupInfo, (cl_kernel kernel, cl_device_id device, cl_kernel_work_group_info param_name, size_t param_value_size, void * param_value, size_t * param_value_size_ret), (kernel, device, param_name, param_value_size, param_value, param_value_size_ret), { return CL_INVALID_OPERATION; })
TL_CL_FORWARD(cl_int, clGetMemObjectInfo, (cl_mem memobj, cl_mem_info param_name, size_t param_value_size, void * param_value, size_t * param_value_size_ret), (memobj, param_name, param_value_size, param_value, param_value_size_ret), { return CL_INVALID_OPERATION; })
TL_CL_FORWARD(cl_int, clGetPlatformIDs, (cl_uint num_entries, cl_platform_id * platforms, cl_uint * num_platforms), (num_entries, platforms, num_platforms), { if (num_platforms != NULL) { *num_platforms = 0; } return CL_PLATFORM_NOT_FOUND_KHR; })
TL_CL_FORWARD(cl_int, clGetPlatformInfo, (cl_platform_id platform, cl_platform_info param_name, size_t param_value_size, void * param_value, size_t * param_value_size_ret), (platform, param_name, param_value_size, param_value, param_value_size_ret), { return CL_INVALID_OPERATION; })
TL_CL_FORWARD(cl_int, clGetProgramBuildInfo, (cl_program program, cl_device_id device, cl_program_build_info param_name, size_t param_value_size, void * param_value, size_t * param_value_size_ret), (program, device, param_name, param_value_size, param_value, param_value_size_ret), { return CL_INVALID_OPERATION; })
TL_CL_FORWARD(cl_int, clGetProgramInfo, (cl_program program, cl_program_info param_name, size_t param_value_size, void * param_value, size_t * param_value_size_ret), (program, param_name, param_value_size, param_value, param_value_size_ret), { return CL_INVALID_OPERATION; })
TL_CL_FORWARD(cl_int, clGetSupportedImageFormats, (cl_context context, cl_mem_flags flags, cl_mem_object_type image_type, cl_uint num_entries, cl_image_format * image_formats, cl_uint * num_image_formats), (context, flags, image_type, num_entries, image_formats, num_image_formats), { return CL_INVALID_OPERATION; })
TL_CL_FORWARD(cl_int, clReleaseEvent, (cl_event event), (event), { return CL_INVALID_OPERATION; })
TL_CL_FORWARD(cl_int, clReleaseKernel, (cl_kernel kernel), (kernel), { return CL_INVALID_OPERATION; })
TL_CL_FORWARD(cl_int, clReleaseMemObject, (cl_mem memobj), (memobj), { return CL_INVALID_OPERATION; })
TL_CL_FORWARD(cl_int, clReleaseProgram, (cl_program program), (program), { return CL_INVALID_OPERATION; })
TL_CL_FORWARD(cl_int, clSetKernelArg, (cl_kernel kernel, cl_uint arg_index, size_t arg_size, const void * arg_value), (kernel, arg_index, arg_size, arg_value), { return CL_INVALID_OPERATION; })
TL_CL_FORWARD(cl_int, clWaitForEvents, (cl_uint num_events, const cl_event * event_list), (num_events, event_list), { return CL_INVALID_OPERATION; })

// Whether the OpenCL driver offers an Adreno GPU, by the test ggml-opencl's own builds choose between themselves with
// (ggml_backend_opencl_score): the device's name says Adreno or Qualcomm, or its version says Adreno. Calls only the
// driver, so it starts no backend; a phone without OpenCL answers no.
int turbollm_opencl_offers_adreno(void) {
    cl_platform_id platforms[16];
    cl_uint        platform_count = 0;
    if (clGetPlatformIDs(16, platforms, &platform_count) != CL_SUCCESS) {
        return 0;
    }
    if (platform_count > 16) {
        platform_count = 16;
    }
    for (cl_uint p = 0; p < platform_count; p++) {
        cl_device_id devices[16];
        cl_uint      device_count = 0;
        if (clGetDeviceIDs(platforms[p], CL_DEVICE_TYPE_GPU, 16, devices, &device_count) != CL_SUCCESS) {
            continue;
        }
        if (device_count > 16) {
            device_count = 16;
        }
        for (cl_uint d = 0; d < device_count; d++) {
            char name[256]    = { 0 };
            char version[256] = { 0 };
            clGetDeviceInfo(devices[d], CL_DEVICE_NAME, sizeof(name) - 1, name, NULL);
            clGetDeviceInfo(devices[d], CL_DEVICE_VERSION, sizeof(version) - 1, version, NULL);
            if (strstr(name, "Adreno") != NULL || strstr(name, "Qualcomm") != NULL || strstr(version, "Adreno") != NULL) {
                return 1;
            }
        }
    }
    return 0;
}
