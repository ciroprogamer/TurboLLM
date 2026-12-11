cmake_minimum_required(VERSION 3.22.1)
project(turbollm_core_llama C CXX)

include(ExternalProject)

# One SHARED library per CPU variant, each statically linking its own build of llama.cpp, llama-server's engine
# (tools/server's server-context library) and the multimodal projector library (tools/mtmd), and exporting only the
# tl_llama_* C ABI (include/tl_llama.h). llama.cpp cannot be add_subdirectory'd twice, so every variant is a
# separate ExternalProject. Built for Android by the core module's Gradle build, for the host by
# `cargo xtask build-llama --host`, which also chooses where the libraries land.

set(TURBOLLM_LLAMA_DIR "" CACHE PATH "llama.cpp sources, as cargo xtask fetch-llama extracts them")
set(TURBOLLM_VARIANTS "base" CACHE STRING "CPU variants to build; a variant the ABI lacks is skipped")
option(TURBOLLM_GPU "Build the OpenCL and Vulkan backends into the arm64-v8a variants" ON)
option(TURBOLLM_OPENCL_ADRENO "Also build ggml-opencl with Qualcomm's Adreno kernels into the dotprod and i8mm variants" ON)
set(TURBOLLM_GPU_HEADERS_DIR "" CACHE PATH
    "OpenCL-Headers, Vulkan-Headers and SPIRV-Headers, as cargo xtask fetch-llama extracts them (default <llama dir>/../gpu)")
set(TURBOLLM_GLSLC "" CACHE FILEPATH
    "glslc for the Vulkan shaders (default: the NDK's). The Mali paths need GL_EXT_integer_dot_product, which NDK r27's glslc lacks")

if(CMAKE_BUILD_TYPE STREQUAL "Debug")
    set(probes_by_default ON)
else()
    set(probes_by_default OFF)
endif()
option(TURBOLLM_TEST_PROBES "Export tl_llama_live_servers and tl_llama_model_shape, for tests" ${probes_by_default})

if(NOT EXISTS "${TURBOLLM_LLAMA_DIR}/CMakeLists.txt")
    message(FATAL_ERROR "llama.cpp not found at '${TURBOLLM_LLAMA_DIR}'. "
                        "Run: cargo xtask fetch-llama --out <dir>")
endif()

# An ExternalProject builds once and is not rebuilt when its sources change, so each pinned tree gets build folders of
# its own, named after the marker fetch-llama stamps it with (the commit and its patches): a new pin starts a fresh
# llama.cpp build instead of linking the archives of the previous one. A tree without a marker is rebuilt every time.
set(llama_source_marker "${TURBOLLM_LLAMA_DIR}/.turbollm-commit")
if(EXISTS "${llama_source_marker}")
    set_property(DIRECTORY APPEND PROPERTY CMAKE_CONFIGURE_DEPENDS "${llama_source_marker}")
    file(READ "${llama_source_marker}" llama_source_stamp)
    string(SHA1 llama_source_key "${llama_source_stamp}")
    string(SUBSTRING "${llama_source_key}" 0 12 llama_source_key)
    set(llama_build_always OFF)
    # The tree has no .git of its own, so llama.cpp's build-info.cmake would ask git about the repository around it
    # (TurboLLM's) and label the build with that commit; the marker's first line is the pinned llama.cpp commit.
    string(REGEX MATCH "^[0-9a-f]+" llama_pinned_commit "${llama_source_stamp}")
    string(SUBSTRING "${llama_pinned_commit}" 0 7 llama_pinned_commit)
    set(llama_build_info_args -DLLAMA_BUILD_COMMIT=${llama_pinned_commit} -DLLAMA_BUILD_NUMBER=0)
else()
    set(llama_source_key "unpinned")
    set(llama_build_always ON)
    set(llama_build_info_args "")
endif()

set(ARM64_MARCH_base    "armv8-a")
set(ARM64_MARCH_dotprod "armv8.2-a+dotprod+fp16")
set(ARM64_MARCH_i8mm    "armv8.6-a+dotprod+i8mm+fp16")

# In link order, for the linkers that read archives once (the others get them in a group).
set(LLAMA_STATIC_LIBS server-context mtmd llama-common llama-common-base cpp-httplib vendor-hash llama ggml ggml-cpu ggml-base)

# The GPU backends join the arm64-v8a variants only; x86_64 is for emulators and stays on the CPU.
if(TURBOLLM_GPU AND ANDROID AND ANDROID_ABI STREQUAL "arm64-v8a")
    set(TURBOLLM_WITH_GPU ON)
else()
    set(TURBOLLM_WITH_GPU OFF)
endif()

if(TURBOLLM_WITH_GPU)
    if(TURBOLLM_GPU_HEADERS_DIR STREQUAL "")
        get_filename_component(TURBOLLM_GPU_HEADERS_DIR "${TURBOLLM_LLAMA_DIR}/../gpu" ABSOLUTE)
    endif()
    foreach(header IN ITEMS "OpenCL-Headers/CL/cl.h" "Vulkan-Headers/include/vulkan/vulkan.hpp"
                            "SPIRV-Headers/include/spirv/unified1/spirv.hpp")
        if(NOT EXISTS "${TURBOLLM_GPU_HEADERS_DIR}/${header}")
            message(FATAL_ERROR "${TURBOLLM_GPU_HEADERS_DIR}/${header} not found. Run: cargo xtask fetch-llama --out <dir>")
        endif()
    endforeach()
    if(TURBOLLM_GLSLC STREQUAL "")
        string(TOLOWER "${CMAKE_HOST_SYSTEM_NAME}-x86_64" host_tag)
        set(TURBOLLM_GLSLC "${ANDROID_NDK}/shader-tools/${host_tag}/glslc${CMAKE_HOST_EXECUTABLE_SUFFIX}")
    endif()
    message(STATUS "Vulkan shaders compiled with ${TURBOLLM_GLSLC}")

    # The OpenCL and Vulkan libraries are opened at run time (src/*_loader.c): a phone without them still loads the
    # variant. find_package in the llama.cpp build only needs a library path, which is this archive.
    add_library(turbollm_gpu_loader STATIC src/opencl_loader.c src/vulkan_loader.c)
    target_include_directories(turbollm_gpu_loader PRIVATE
        "${TURBOLLM_GPU_HEADERS_DIR}/OpenCL-Headers"
        "${TURBOLLM_GPU_HEADERS_DIR}/Vulkan-Headers/include")
    target_compile_options(turbollm_gpu_loader PRIVATE -fvisibility=hidden)
    set_target_properties(turbollm_gpu_loader PROPERTIES ARCHIVE_OUTPUT_DIRECTORY "${CMAKE_CURRENT_BINARY_DIR}/gpu-loader")
    set(TURBOLLM_GPU_LOADER
        "${CMAKE_CURRENT_BINARY_DIR}/gpu-loader/${CMAKE_STATIC_LIBRARY_PREFIX}turbollm_gpu_loader${CMAKE_STATIC_LIBRARY_SUFFIX}")

    # SPIRV-Headers is header-only; its CMake package exists only once installed, so this one stands in for it.
    set(spirv_config_dir "${CMAKE_CURRENT_BINARY_DIR}/spirv-headers-config")
    file(WRITE "${spirv_config_dir}/SPIRV-HeadersConfig.cmake"
        "if(NOT TARGET SPIRV-Headers::SPIRV-Headers)\n"
        "    add_library(SPIRV-Headers::SPIRV-Headers INTERFACE IMPORTED)\n"
        "    set_target_properties(SPIRV-Headers::SPIRV-Headers PROPERTIES INTERFACE_INCLUDE_DIRECTORIES\n"
        "        \"${TURBOLLM_GPU_HEADERS_DIR}/SPIRV-Headers/include\")\n"
        "endif()\n")
endif()

# llama.cpp is always built as llama.cpp's own release builds are (Release, -O3), whatever this build's type, so the
# in-app engine runs as fast as llama-server built from the same tree. The engine's own sources keep the build type's
# flags, so they stay debuggable.
set(LLAMA_BUILD_TYPE "Release")

if(NOT ANDROID AND NOT MSVC)
    find_package(Threads REQUIRED)
endif()

function(abi_supports_variant variant out_supported)
    if(ANDROID_ABI STREQUAL "arm64-v8a" AND DEFINED ARM64_MARCH_${variant})
        set(${out_supported} TRUE PARENT_SCOPE)
    elseif(variant STREQUAL "base")
        set(${out_supported} TRUE PARENT_SCOPE)
    else()
        set(${out_supported} FALSE PARENT_SCOPE)
    endif()
endfunction()

function(variant_arch_flags variant out_flags)
    if(ANDROID_ABI STREQUAL "arm64-v8a")
        set(${out_flags} "-march=${ARM64_MARCH_${variant}}" PARENT_SCOPE)
    else()
        set(${out_flags} "" PARENT_SCOPE)
    endif()
endfunction()

# What each llama.cpp build needs to match this one: the NDK toolchain on Android, the host compiler elsewhere.
# MSVC keeps its default flags (they carry /EHsc), and a DLL exports nothing it is not told to.
function(llama_toolchain_args arch_flags out_args)
    set(hidden_flags "${arch_flags} -fvisibility=hidden -fvisibility-inlines-hidden -ffunction-sections -fdata-sections")
    if(ANDROID)
        set(args
            -DCMAKE_TOOLCHAIN_FILE=${CMAKE_TOOLCHAIN_FILE}
            -DCMAKE_MAKE_PROGRAM=${CMAKE_MAKE_PROGRAM}
            -DANDROID_ABI=${ANDROID_ABI}
            -DANDROID_PLATFORM=${ANDROID_PLATFORM}
            -DANDROID_STL=c++_static
            -DCMAKE_C_FLAGS=${hidden_flags}
            -DCMAKE_CXX_FLAGS=${hidden_flags})
    elseif(MSVC)
        set(args "")
    else()
        set(args
            -DCMAKE_POSITION_INDEPENDENT_CODE=ON
            -DCMAKE_C_FLAGS=${hidden_flags}
            -DCMAKE_CXX_FLAGS=${hidden_flags})
    endif()
    set(${out_args} "${args}" PARENT_SCOPE)
endfunction()

# The GPU backends of a variant's llama.cpp build. ggml's registry registers only the CPU backend on its own (the
# -U flags take the GGML_USE_* macros away from ggml-backend-reg.cpp, their only reader): the session registers OpenCL
# and Vulkan when a load first asks for a GPU, so a model loaded on the CPU never starts a GPU driver.
function(llama_gpu_args out_args out_flags)
    if(NOT TURBOLLM_WITH_GPU)
        set(${out_args} "" PARENT_SCOPE)
        set(${out_flags} "" PARENT_SCOPE)
        return()
    endif()
    set(loader "${TURBOLLM_GPU_LOADER}")
    set(${out_args}
        -DGGML_OPENCL=ON
        -DGGML_OPENCL_USE_ADRENO_KERNELS=OFF
        -DGGML_OPENCL_EMBED_KERNELS=ON
        "-DOpenCL_INCLUDE_DIR=${TURBOLLM_GPU_HEADERS_DIR}/OpenCL-Headers"
        "-DOpenCL_LIBRARY=${loader}"
        -DGGML_VULKAN=ON
        "-DVulkan_INCLUDE_DIR=${TURBOLLM_GPU_HEADERS_DIR}/Vulkan-Headers/include"
        "-DVulkan_LIBRARY=${loader}"
        "-DVulkan_GLSLC_EXECUTABLE=${TURBOLLM_GLSLC}"
        "-DSPIRV-Headers_DIR=${spirv_config_dir}"
        PARENT_SCOPE)
    set(${out_flags} "-UGGML_USE_OPENCL -UGGML_USE_VULKAN" PARENT_SCOPE)
endfunction()

# ggml-opencl built with Qualcomm's Adreno kernels (GGML_OPENCL_USE_ADRENO_KERNELS) refuses every GPU that is not an
# Adreno, so one build cannot serve both. The variants every Snapdragon from the 845 on runs (dotprod, i8mm) carry it beside
# the generic build: built once, for the dotprod CPU, with every symbol it defines renamed tl_adreno_* so the two link into
# one library. The session registers it instead of the generic one when the OpenCL driver offers an Adreno GPU
# (src/placement.cpp, register_opencl).
set(TURBOLLM_ADRENO_VARIANTS dotprod i8mm)
set(TURBOLLM_ADRENO_PREFIX tl_adreno_)

function(add_adreno_opencl_build out_archive)
    set(binary_dir "${CMAKE_CURRENT_BINARY_DIR}/opencl_adreno-${llama_source_key}")
    set(archive_dir "${binary_dir}/archives")
    set(built "${archive_dir}/${CMAKE_STATIC_LIBRARY_PREFIX}ggml-opencl${CMAKE_STATIC_LIBRARY_SUFFIX}")
    set(renamed "${binary_dir}/renamed/${CMAKE_STATIC_LIBRARY_PREFIX}ggml-opencl-adreno${CMAKE_STATIC_LIBRARY_SUFFIX}")
    string(TOUPPER "${LLAMA_BUILD_TYPE}" build_type_upper)
    llama_toolchain_args("-march=${ARM64_MARCH_dotprod} -UGGML_USE_OPENCL -UGGML_USE_VULKAN" toolchain_args)

    ExternalProject_Add(llama_opencl_adreno
        PREFIX "${binary_dir}-prefix"
        SOURCE_DIR "${TURBOLLM_LLAMA_DIR}"
        BINARY_DIR "${binary_dir}"
        CMAKE_ARGS
            ${toolchain_args}
            -DCMAKE_BUILD_TYPE=${LLAMA_BUILD_TYPE}
            -DCMAKE_ARCHIVE_OUTPUT_DIRECTORY=${archive_dir}
            -DCMAKE_ARCHIVE_OUTPUT_DIRECTORY_${build_type_upper}=${archive_dir}
            -DBUILD_SHARED_LIBS=OFF
            -DGGML_BACKEND_DL=OFF
            -DGGML_NATIVE=OFF
            -DGGML_OPENMP=OFF
            -DGGML_LLAMAFILE=OFF
            -DLLAMA_BUILD_COMMON=OFF
            -DLLAMA_BUILD_TESTS=OFF
            -DLLAMA_BUILD_TOOLS=OFF
            -DLLAMA_BUILD_EXAMPLES=OFF
            -DLLAMA_BUILD_SERVER=OFF
            -DLLAMA_BUILD_APP=OFF
            -DLLAMA_OPENSSL=OFF
            ${llama_build_info_args}
            -DGGML_OPENCL=ON
            -DGGML_OPENCL_USE_ADRENO_KERNELS=ON
            -DGGML_OPENCL_EMBED_KERNELS=ON
            "-DOpenCL_INCLUDE_DIR=${TURBOLLM_GPU_HEADERS_DIR}/OpenCL-Headers"
            "-DOpenCL_LIBRARY=${TURBOLLM_GPU_LOADER}"
            -DGGML_VULKAN=OFF
        BUILD_COMMAND ${CMAKE_COMMAND} --build <BINARY_DIR> --config ${LLAMA_BUILD_TYPE} --target ggml-opencl
        BUILD_ALWAYS ${llama_build_always}
        INSTALL_COMMAND ""
        BUILD_BYPRODUCTS "${built}"
    )
    add_dependencies(llama_opencl_adreno turbollm_gpu_loader)

    set(script "${CMAKE_CURRENT_SOURCE_DIR}/cmake/prefix_archive_symbols.cmake")
    add_custom_command(
        OUTPUT "${renamed}"
        COMMAND ${CMAKE_COMMAND} -E make_directory "${binary_dir}/renamed"
        COMMAND ${CMAKE_COMMAND} "-DNM=${CMAKE_NM}" "-DOBJCOPY=${CMAKE_OBJCOPY}" "-DIN=${built}" "-DOUT=${renamed}"
                "-DPREFIX=${TURBOLLM_ADRENO_PREFIX}" -P "${script}"
        DEPENDS "${built}" llama_opencl_adreno "${script}"
        COMMENT "Renaming the Adreno build of ggml-opencl to ${TURBOLLM_ADRENO_PREFIX}*"
        VERBATIM)
    add_custom_target(turbollm_opencl_adreno DEPENDS "${renamed}")
    set(${out_archive} "${renamed}" PARENT_SCOPE)
endfunction()

function(add_llama_static_build variant arch_flags out_archives)
    set(binary_dir "${CMAKE_CURRENT_BINARY_DIR}/v_${variant}-${llama_source_key}")
    set(archive_dir "${binary_dir}/archives")
    string(TOUPPER "${LLAMA_BUILD_TYPE}" build_type_upper)
    set(libs ${LLAMA_STATIC_LIBS})
    if(TURBOLLM_WITH_GPU)
        list(APPEND libs ggml-opencl ggml-vulkan)
    endif()
    list(TRANSFORM libs PREPEND "${archive_dir}/${CMAKE_STATIC_LIBRARY_PREFIX}" OUTPUT_VARIABLE archives)
    list(TRANSFORM archives APPEND "${CMAKE_STATIC_LIBRARY_SUFFIX}")
    llama_gpu_args(gpu_args gpu_flags)
    llama_toolchain_args("${arch_flags} ${gpu_flags}" toolchain_args)

    ExternalProject_Add(llama_${variant}
        PREFIX "${binary_dir}-prefix"
        SOURCE_DIR "${TURBOLLM_LLAMA_DIR}"
        BINARY_DIR "${binary_dir}"
        CMAKE_ARGS
            ${toolchain_args}
            -DCMAKE_BUILD_TYPE=${LLAMA_BUILD_TYPE}
            -DCMAKE_ARCHIVE_OUTPUT_DIRECTORY=${archive_dir}
            -DCMAKE_ARCHIVE_OUTPUT_DIRECTORY_${build_type_upper}=${archive_dir}
            -DBUILD_SHARED_LIBS=OFF
            -DGGML_BACKEND_DL=OFF
            -DGGML_NATIVE=OFF
            -DGGML_OPENMP=OFF
            -DGGML_LLAMAFILE=OFF
            -DGGML_VULKAN=OFF
            -DLLAMA_BUILD_COMMON=ON
            -DLLAMA_BUILD_TESTS=OFF
            -DLLAMA_BUILD_TOOLS=ON
            -DLLAMA_BUILD_EXAMPLES=OFF
            -DLLAMA_BUILD_SERVER=ON
            -DLLAMA_BUILD_UI=OFF
            -DLLAMA_USE_PREBUILT_UI=OFF
            -DLLAMA_TOOLS_INSTALL=OFF
            -DLLAMA_BUILD_APP=OFF
            -DLLAMA_OPENSSL=OFF
            -DLLAMA_SUBPROCESS=OFF
            ${llama_build_info_args}
            ${gpu_args}
        BUILD_COMMAND ${CMAKE_COMMAND} --build <BINARY_DIR> --config ${LLAMA_BUILD_TYPE} --target server-context mtmd
        BUILD_ALWAYS ${llama_build_always}
        INSTALL_COMMAND ""
        BUILD_BYPRODUCTS ${archives}
    )
    if(TURBOLLM_WITH_GPU)
        add_dependencies(llama_${variant} turbollm_gpu_loader)
    endif()
    set(${out_archives} "${archives}" PARENT_SCOPE)
endfunction()

function(add_variant_library variant)
    variant_arch_flags(${variant} arch_flags)
    add_llama_static_build(${variant} "${arch_flags}" archives)

    set(target turbollm_core_llama_${variant})
    add_library(${target} SHARED src/tl_llama.cpp src/server_engine.cpp src/placement.cpp src/llama_log.cpp)
    target_compile_features(${target} PRIVATE cxx_std_17)
    add_dependencies(${target} llama_${variant})
    target_include_directories(${target} PRIVATE
        "${CMAKE_CURRENT_SOURCE_DIR}/include"
        "${TURBOLLM_LLAMA_DIR}/include"
        "${TURBOLLM_LLAMA_DIR}/common"
        "${TURBOLLM_LLAMA_DIR}/ggml/include"
        "${TURBOLLM_LLAMA_DIR}/tools/server"
        "${TURBOLLM_LLAMA_DIR}/tools/mtmd"
        "${TURBOLLM_LLAMA_DIR}/vendor")
    if(TURBOLLM_WITH_GPU)
        target_compile_definitions(${target} PRIVATE TURBOLLM_GPU_BACKENDS)
        if(TARGET turbollm_opencl_adreno AND variant IN_LIST TURBOLLM_ADRENO_VARIANTS)
            target_compile_definitions(${target} PRIVATE TURBOLLM_OPENCL_ADRENO)
            list(APPEND archives "${TURBOLLM_OPENCL_ADRENO_ARCHIVE}")
            add_dependencies(${target} turbollm_opencl_adreno)
        endif()
        list(APPEND archives "${TURBOLLM_GPU_LOADER}")
        add_dependencies(${target} turbollm_gpu_loader)
    endif()
    hide_everything_but_the_abi(${target} "${arch_flags}")
    link_llama(${target} "${archives}")
    add_test_probes(${target})
endfunction()

function(hide_everything_but_the_abi target arch_flags)
    if(MSVC)
        export_the_abi_through_a_def_file(${target})
        return()
    endif()
    separate_arguments(arch_flag_list UNIX_COMMAND "${arch_flags}")
    target_compile_options(${target} PRIVATE ${arch_flag_list} -fvisibility=hidden -fvisibility-inlines-hidden)
    if(APPLE)
        target_link_options(${target} PRIVATE -Wl,-dead_strip "-Wl,-exported_symbol,_tl_llama_*")
    else()
        target_link_options(${target} PRIVATE -Wl,--exclude-libs,ALL -Wl,--gc-sections
            "-Wl,--version-script=${CMAKE_CURRENT_SOURCE_DIR}/tl_llama.map")
        set_property(TARGET ${target} APPEND PROPERTY LINK_DEPENDS "${CMAKE_CURRENT_SOURCE_DIR}/tl_llama.map")
    endif()
endfunction()

# A DLL exports only what it is told to. The names come from the header, so the two cannot drift apart.
function(export_the_abi_through_a_def_file target)
    file(STRINGS "${CMAKE_CURRENT_SOURCE_DIR}/include/tl_llama.h" declarations REGEX "tl_llama_[a-z_]+\\(")
    set(exports "")
    foreach(declaration IN LISTS declarations)
        string(REGEX MATCH "tl_llama_[a-z_]+" name "${declaration}")
        if(name MATCHES "^tl_llama_(live_servers|model_shape)$" AND NOT TURBOLLM_TEST_PROBES)
            continue()
        endif()
        string(APPEND exports "    ${name}\n")
    endforeach()
    set(def_file "${CMAKE_CURRENT_BINARY_DIR}/${target}.def")
    file(WRITE "${def_file}" "EXPORTS\n${exports}")
    target_sources(${target} PRIVATE "${def_file}")
endfunction()

function(link_llama target archives)
    if(ANDROID)
        target_link_libraries(${target} PRIVATE -Wl,--start-group ${archives} -Wl,--end-group android log dl)
    elseif(MSVC OR APPLE)
        target_link_libraries(${target} PRIVATE ${archives})
    else()
        target_link_libraries(${target} PRIVATE -Wl,--start-group ${archives} -Wl,--end-group Threads::Threads)
    endif()
endfunction()

function(add_test_probes target)
    if(TURBOLLM_TEST_PROBES)
        target_sources(${target} PRIVATE src/test_probes.cpp)
        target_compile_definitions(${target} PRIVATE TURBOLLM_TEST_PROBES)
    endif()
endfunction()

if(TURBOLLM_WITH_GPU AND TURBOLLM_OPENCL_ADRENO)
    foreach(variant IN LISTS TURBOLLM_ADRENO_VARIANTS)
        abi_supports_variant(${variant} supported)
        if(supported AND variant IN_LIST TURBOLLM_VARIANTS AND NOT TARGET turbollm_opencl_adreno)
            add_adreno_opencl_build(TURBOLLM_OPENCL_ADRENO_ARCHIVE)
        endif()
    endforeach()
endif()

foreach(variant IN LISTS TURBOLLM_VARIANTS)
    abi_supports_variant(${variant} supported)
    if(supported)
        add_variant_library(${variant})
    endif()
endforeach()
