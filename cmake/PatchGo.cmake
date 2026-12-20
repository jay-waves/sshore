if(NOT ROOT OR CMAKE_CURRENT_BINARY_DIR STREQUAL ROOT)
    message(FATAL_ERROR "Prepare the Go workspace in a separate build directory")
endif()

set(module golang.org/x/crypto)
set(deps "${CMAKE_CURRENT_BINARY_DIR}/deps")
set(src "${deps}/x-crypto")
set(ENV{GOWORK} off)
execute_process(COMMAND "${GO}" mod download -json "${module}"
    WORKING_DIRECTORY "${ROOT}" OUTPUT_VARIABLE metadata COMMAND_ERROR_IS_FATAL ANY)
string(JSON dir GET "${metadata}" Dir)
string(JSON version GET "${metadata}" Version)

# Always patch a fresh, writable copy. Leave the Go module cache untouched.
file(REMOVE_RECURSE "${src}")
file(COPY "${dir}/" DESTINATION "${src}" NO_SOURCE_PERMISSIONS)
execute_process(COMMAND "${CMAKE_COMMAND}" -E env "GIT_CEILING_DIRECTORIES=${deps}"
    "${GIT}" apply --no-index "${CMAKE_CURRENT_LIST_DIR}/patches/x-crypto-ssh.patch"
    WORKING_DIRECTORY "${src}" COMMAND_ERROR_IS_FATAL ANY)

set(ENV{GOWORK} "${CMAKE_CURRENT_BINARY_DIR}/go.work")
file(REMOVE "$ENV{GOWORK}")
execute_process(COMMAND "${GO}" work init "${ROOT}" COMMAND_ERROR_IS_FATAL ANY)
execute_process(COMMAND "${GO}" work edit "-replace=${module}@${version}=./deps/x-crypto"
    COMMAND_ERROR_IS_FATAL ANY)
