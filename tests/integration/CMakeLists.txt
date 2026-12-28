set(bin "${CMAKE_RUNTIME_OUTPUT_DIRECTORY}")
function(integration_test suite pattern)
    add_test(NAME integration-${suite}
        COMMAND ${go_cmd} test -count=1 -tags=integration -run "${pattern}" ./tests/integration
        WORKING_DIRECTORY "${PROJECT_SOURCE_DIR}")
    set_tests_properties(integration-${suite} PROPERTIES LABELS integration
        ENVIRONMENT "SSHO_HOME=${CMAKE_BINARY_DIR}/test-home/${suite};SSHO_ID=;${ARGN}")
endfunction()

file(MAKE_DIRECTORY "${CMAKE_BINARY_DIR}/tmp")
integration_test(account "^Test(CLI|ServiceProtocol)$" "SSHO_TEST_CLIENT=${client}")
integration_test(ssh "^Test(SSHHostCertificateTrust|SSHFileTrust|SSHPublicKeyAuthentication)$")
integration_test(tunnel "^Test(Tunnel|WSLVSock)"
    "SSHO_CAPTURE=$<TARGET_FILE:ssho-capture>" "SSHO_FORWARD=$<TARGET_FILE:ssho-forward>")
integration_test(mount "^Test(NativeMount.*)$"
    "TMP=${CMAKE_BINARY_DIR}/tmp" "TEMP=${CMAKE_BINARY_DIR}/tmp"
    "SSHO_MOUNT_PROBE=$<TARGET_FILE:ssho-mount-probe>" "SSHO_FS_SERVER=$<TARGET_FILE:ssho-export>")

set_property(TEST integration-account integration-ssh integration-tunnel integration-mount
    APPEND PROPERTY LABELS integration-local)
add_custom_target(integration-local DEPENDS ssho ssho-export ssho-mount-probe ssho-capture ssho-forward)
set(mount_pattern "MountWorkerShutdown|ReverseMountDisconnect")
if(WIN32)
    set(pattern "${mount_pattern}")
    string(APPEND pattern "|WindowsWorkerTerminal|WindowsConPTY|WindowsInventoryReadPreservesDatabasePermissions|WindowsBreakaway"
        "|WindowsMount.*")
    add_custom_target(fast-daemon
        COMMAND ${go_cmd} build -tags=testclock -o "${bin}/fast-daemon.exe" ./cmd/ssho
        WORKING_DIRECTORY "${PROJECT_SOURCE_DIR}" VERBATIM)
    install(PROGRAMS "${bin}/fast-daemon.exe" DESTINATION . COMPONENT fixture)
    set(shell_env "SSHO_TEST_WINDOWS_CLIENT=${client}" "SSHO_TEST_FAST_DAEMON=${bin}/fast-daemon.exe")
else()
    set(pattern "OpenSSH|ShellCgroup")
    integration_test(fuse "^Test(${mount_pattern})$" "SSHO_TEST_MOUNT=$<TARGET_FILE:ssho-mount>")
    add_dependencies(integration-local ssho-mount)
endif()
integration_test(shell "^Test(PlainShellReuse|WindowsWorkerTerminal|WindowsConPTY|WindowsBreakaway)$"
    "SSHO_TEST_CLIENT=${client}" ${shell_env})

file(WRITE "${CMAKE_BINARY_DIR}/pattern" "^Test(${pattern})$")
set(test_exe "${bin}/integration.test${CMAKE_EXECUTABLE_SUFFIX}")
install(PROGRAMS "${test_exe}" DESTINATION . COMPONENT fixture)
install(FILES "${CMAKE_BINARY_DIR}/pattern" DESTINATION . COMPONENT fixture)
add_custom_target(integration
    COMMAND ${go_cmd} test -tags=integration -c -o "${test_exe}" ./tests/integration
    WORKING_DIRECTORY "${PROJECT_SOURCE_DIR}" DEPENDS runtime VERBATIM)
if(WIN32)
    add_dependencies(integration fast-daemon)
else()
    set(session_test "${bin}/session.test")
    add_custom_target(session-fixture
        COMMAND ${go_cmd} test -tags=integration -c -o "${session_test}" ./cmd/ssho
        WORKING_DIRECTORY "${PROJECT_SOURCE_DIR}" VERBATIM)
    add_dependencies(integration session-fixture)
    install(PROGRAMS "${session_test}" DESTINATION . COMPONENT fixture)
endif()
