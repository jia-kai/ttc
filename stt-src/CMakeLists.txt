cmake_minimum_required(VERSION 3.28)
project(stt LANGUAGES C CXX)
set(CMAKE_EXPORT_COMPILE_COMMANDS ON)
find_package(Qt6 REQUIRED COMPONENTS Widgets Multimedia Concurrent)
find_package(X11 REQUIRED COMPONENTS Xtst)

include(FetchContent)
set(CMAKE_POLICY_DEFAULT_CMP0077 NEW)
set(BUILD_SHARED_LIBS OFF)

# Arch splits both sets of headers out of the loader and shader compiler.
# Prefer system packages; the pinned fallbacks only supply build-time headers.
find_program(Vulkan_GLSLC_EXECUTABLE glslc)
find_library(Vulkan_LIBRARY vulkan)
if(Vulkan_GLSLC_EXECUTABLE AND Vulkan_LIBRARY)
    set(vulkan_default ON)
endif()
option(STT_VULKAN "Build the Vulkan inference backend" ${vulkan_default})
if(STT_VULKAN)
    find_path(Vulkan_INCLUDE_DIR vulkan/vulkan.h)
    if(NOT Vulkan_INCLUDE_DIR)
        FetchContent_Declare(vulkan_headers EXCLUDE_FROM_ALL
            URL https://codeload.github.com/KhronosGroup/Vulkan-Headers/tar.gz/refs/tags/v1.4.350
            URL_HASH SHA256=6dd105e5cc7ddab6e7b611ae2c1872740d1727557cc8bf9daf13d6de1e4b3999)
        FetchContent_MakeAvailable(vulkan_headers)
        set(Vulkan_INCLUDE_DIR "${vulkan_headers_SOURCE_DIR}/include")
    endif()
    find_package(SPIRV-Headers CONFIG QUIET)
    if(NOT SPIRV-Headers_FOUND)
        FetchContent_Declare(SPIRV-Headers EXCLUDE_FROM_ALL OVERRIDE_FIND_PACKAGE
            URL https://codeload.github.com/KhronosGroup/SPIRV-Headers/tar.gz/refs/tags/vulkan-sdk-1.4.350.0
            URL_HASH SHA256=9905d9341f20388adb852c77dd982f2c4d539fd68e6c1f1bcebf034715f2d1d5)
        FetchContent_MakeAvailable(SPIRV-Headers)
    endif()
endif()
set(TRANSCRIBE_VULKAN ${STT_VULKAN})
# Let whisper.cpp reuse transcribe.cpp's ggml target. Two independent copies
# would export the same symbols with different backend ABIs.
set(TRANSCRIBE_BUILD_EXAMPLES OFF)
set(TRANSCRIBE_BUILD_TESTS OFF)
set(TRANSCRIBE_USE_OPENMP ON)
FetchContent_Declare(transcribe EXCLUDE_FROM_ALL
    URL https://codeload.github.com/handy-computer/transcribe.cpp/tar.gz/fcdf11ce393741db1bf7a84c9d3b6d74c6684866
    URL_HASH SHA256=2549f11a50447b95db742844b0c1f7c9eb4a9fa9408aa23ff800e34aa7a1a8a2)
FetchContent_MakeAvailable(transcribe)
# Upstream assumes it is the top-level CMake project for this include path.
target_include_directories(transcribe PUBLIC "${transcribe_SOURCE_DIR}/include")
# Apply the step-placement hook to a private copy of the pinned runner, never
# to the downloaded source. Keep the original source's local include search.
find_program(PATCH_EXECUTABLE patch REQUIRED)
set(qwen_dir "${transcribe_SOURCE_DIR}/src/arch/qwen3_asr")
set(qwen_runner "${CMAKE_CURRENT_BINARY_DIR}/qwen_model.cpp")
add_custom_command(OUTPUT "${qwen_runner}"
    COMMAND "${PATCH_EXECUTABLE}" --batch --fuzz=0 -o "${qwen_runner}"
            "${qwen_dir}/model.cpp" "${CMAKE_CURRENT_SOURCE_DIR}/qwen.patch"
    DEPENDS "${qwen_dir}/model.cpp" qwen.patch VERBATIM)
set_source_files_properties("${qwen_dir}/model.cpp" TARGET_DIRECTORY transcribe PROPERTIES HEADER_FILE_ONLY ON)
set_source_files_properties("${qwen_runner}" TARGET_DIRECTORY transcribe PROPERTIES
    GENERATED ON INCLUDE_DIRECTORIES "${qwen_dir};${CMAKE_CURRENT_SOURCE_DIR}")
add_custom_target(qwen_runner DEPENDS "${qwen_runner}")
add_dependencies(transcribe qwen_runner)
target_sources(transcribe PRIVATE "${qwen_runner}")
set(WHISPER_BUILD_EXAMPLES OFF)
set(WHISPER_BUILD_TESTS OFF)
set(WHISPER_BUILD_SERVER OFF)
FetchContent_Declare(whisper EXCLUDE_FROM_ALL
    URL https://codeload.github.com/ggml-org/whisper.cpp/tar.gz/c331e9ca30b539cb5104150cabd654b6d6cd011c
    URL_HASH SHA256=eb9477674d4688b6ceb2681730b1ebb7967c14330e951a8dd30a925feaa11643)
FetchContent_MakeAvailable(whisper)

set(CMAKE_AUTOMOC ON)
set(CMAKE_CXX_STANDARD 23)
set(CMAKE_CXX_STANDARD_REQUIRED ON)
set(CMAKE_CXX_EXTENSIONS OFF)
set(CMAKE_CXX_SCAN_FOR_MODULES OFF)
# Only the ggml caller gets the alias; the hook can still call the upstream dispatcher.
set(GGML_CPU_DIR "${transcribe_SOURCE_DIR}/ggml/src/ggml-cpu")
set_property(SOURCE "${GGML_CPU_DIR}/ggml-cpu.c" TARGET_DIRECTORY ggml-cpu
    APPEND PROPERTY COMPILE_DEFINITIONS llamafile_sgemm=stt_sgemm)
target_sources(ggml-cpu PRIVATE "${CMAKE_CURRENT_SOURCE_DIR}/cpu_gemm.cpp")
set_property(TARGET ggml-cpu PROPERTY CXX_STANDARD 23)
add_library(desktop STATIC desktop.cpp overlay.cpp)
target_link_libraries(desktop PUBLIC Qt6::Widgets X11::X11 X11::Xtst)
add_executable(stt main.cpp dictation.cpp engine.cpp)
target_link_libraries(stt PRIVATE desktop Qt6::Multimedia Qt6::Concurrent parakeet whisper transcribe)
add_executable(draft_bench EXCLUDE_FROM_ALL draft_bench.cpp engine.cpp)
target_link_libraries(draft_bench PRIVATE Qt6::Core parakeet whisper transcribe)
add_executable(desktop_test EXCLUDE_FROM_ALL desktop_test.cpp)
target_link_libraries(desktop_test PRIVATE desktop)
add_executable(kernel_test EXCLUDE_FROM_ALL kernel_test.cpp)
target_include_directories(kernel_test PRIVATE "${transcribe_SOURCE_DIR}/ggml/src")
target_link_libraries(kernel_test PRIVATE ggml)
