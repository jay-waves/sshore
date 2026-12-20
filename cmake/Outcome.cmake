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
FetchContent_MakeAvailable(outcome quickcpplib)

add_library(ssho-outcome INTERFACE)
add_library(outcome::outcome ALIAS ssho-outcome)
# Outcome's public headers include QuickCppLib directly.
target_include_directories(ssho-outcome SYSTEM INTERFACE
    "${outcome_SOURCE_DIR}/include"
    "${quickcpplib_SOURCE_DIR}/include")
