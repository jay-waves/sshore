include(FetchContent)

# Use the submodule revisions recorded by LLFIO, skipping its documentation tree.
FetchContent_Declare(llfio
    GIT_REPOSITORY https://github.com/ned14/llfio.git
    GIT_TAG 61a9728319027eca931bc323ab446966f9a08140
    GIT_SUBMODULES include/llfio/ntkernel-error-category include/llfio/wg14_signals
    GIT_SUBMODULES_RECURSE FALSE
    SOURCE_SUBDIR headers-only)
FetchContent_MakeAvailable(llfio)

add_library(ssho-llfio INTERFACE)
add_library(llfio::llfio ALIAS ssho-llfio)
target_include_directories(ssho-llfio SYSTEM INTERFACE "${llfio_SOURCE_DIR}/include")
target_link_libraries(ssho-llfio INTERFACE outcome::outcome)

if(WIN32)
    set(ntkernel_dir "${llfio_SOURCE_DIR}/include/llfio/ntkernel-error-category")
    target_sources(ssho-llfio INTERFACE "${ntkernel_dir}/src/ntkernel_category.cpp")
    target_include_directories(ssho-llfio SYSTEM INTERFACE "${ntkernel_dir}/include")
    target_compile_definitions(ssho-llfio INTERFACE NTKERNEL_ERROR_CATEGORY_INLINE=0)
    target_link_libraries(ssho-llfio INTERFACE ntdll)
endif()
