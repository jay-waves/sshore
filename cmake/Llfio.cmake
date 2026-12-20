include(FetchContent)

# Consume the headers without running upstream's configure-time bootstrap.
FetchContent_Declare(outcome
    URL https://codeload.github.com/ned14/outcome/tar.gz/3449c008e53393da9bf7ac58987aa1e6cfb21a57
    URL_HASH SHA256=49bec50be48aa7764d5db2659203270f3a53422801659336c9e5d358c56cb3dc
    SOURCE_SUBDIR headers-only)
FetchContent_Declare(quickcpplib
    URL https://codeload.github.com/ned14/quickcpplib/tar.gz/11190d4ee2d8c1f13fe4a60cfbfb9350e121b4ec
    URL_HASH SHA256=769715373d3043365ee0705b0fa5f7293b58da13355418df265a679f79a9c066
    SOURCE_SUBDIR headers-only)

# Use the submodule revisions recorded by LLFIO, skipping its documentation tree.
FetchContent_Declare(llfio
    GIT_REPOSITORY https://github.com/ned14/llfio.git
    GIT_TAG 61a9728319027eca931bc323ab446966f9a08140
    GIT_SUBMODULES include/llfio/ntkernel-error-category include/llfio/wg14_signals
    GIT_SUBMODULES_RECURSE FALSE
    SOURCE_SUBDIR headers-only)
FetchContent_MakeAvailable(outcome quickcpplib llfio)

add_library(ssho-llfio INTERFACE)
add_library(llfio::llfio ALIAS ssho-llfio)
target_include_directories(ssho-llfio SYSTEM INTERFACE
    "${llfio_SOURCE_DIR}/include"
    "${outcome_SOURCE_DIR}/include"
    "${quickcpplib_SOURCE_DIR}/include")

if(WIN32)
    set(ntkernel_dir "${llfio_SOURCE_DIR}/include/llfio/ntkernel-error-category")
    target_sources(ssho-llfio INTERFACE "${ntkernel_dir}/src/ntkernel_category.cpp")
    target_include_directories(ssho-llfio SYSTEM INTERFACE "${ntkernel_dir}/include")
    target_compile_definitions(ssho-llfio INTERFACE NTKERNEL_ERROR_CATEGORY_INLINE=0)
    target_link_libraries(ssho-llfio INTERFACE ntdll)
endif()
