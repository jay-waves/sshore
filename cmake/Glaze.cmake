include(FetchContent)

set(glaze_DISABLE_ALWAYS_INLINE ON)
set(glaze_ENABLE_REFLECTION26 OFF)
FetchContent_Declare(glaze
    URL https://codeload.github.com/stephenberry/glaze/tar.gz/refs/tags/v9.1.0
    URL_HASH SHA256=55f8a675397c505f9bee6c160e1c26b0085868f185d04d7a7727531fdbff4bd4
    EXCLUDE_FROM_ALL)
if(CMAKE_CXX_COMPILER_ID STREQUAL "GNU" AND CMAKE_CXX_COMPILER_VERSION VERSION_GREATER_EQUAL 16)
    set(glaze_ENABLE_REFLECTION26 ON)
endif()
FetchContent_MakeAvailable(glaze)

if(glaze_ENABLE_REFLECTION26)
    target_compile_features(glaze_glaze INTERFACE cxx_std_26)
    target_compile_options(glaze_glaze INTERFACE $<$<COMPILE_LANGUAGE:CXX>:-freflection>)
endif()
