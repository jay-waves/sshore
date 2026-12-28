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
integration_test(ssh "^Test(SSHPing|SSHHostCertificateTrust|SSHFileTrust|SSHPublicKeyAuthentication|NativeCLIFailedLogin)$"
    "SSHO_TEST_CLIENT=${client}")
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
    string(APPEND pattern "|WindowsWorkerTerminal|WindowsConPTY|WindowsInventoryReadPreservesHistoryPermissions|WindowsBreakaway"
        "|WindowsCopyID|WindowsMount.*")
    add_custom_target(fast-daemon
        COMMAND ${go_cmd} build -tags=testclock -o "${bin}/fast-daemon.exe" ./cmd/ssho
        WORKING_DIRECTORY "${PROJECT_SOURCE_DIR}" VERBATIM)
    install(PROGRAMS "${bin}/fast-daemon.exe" DESTINATION . COMPONENT fixture)
    set(shell_env "SSHO_TEST_WINDOWS_CLIENT=${client}" "SSHO_TEST_FAST_DAEMON=${bin}/fast-daemon.exe")
    file(WRITE "${CMAKE_BINARY_DIR}/pattern" "^Test(${pattern})$")
    set(test_exe "${bin}/integration.test${CMAKE_EXECUTABLE_SUFFIX}")
    install(PROGRAMS "${test_exe}" DESTINATION . COMPONENT fixture)
    install(FILES "${CMAKE_BINARY_DIR}/pattern" DESTINATION . COMPONENT fixture)
    add_custom_target(integration
        COMMAND ${go_cmd} test -tags=integration -c -o "${test_exe}" ./tests/integration
        WORKING_DIRECTORY "${PROJECT_SOURCE_DIR}" DEPENDS runtime VERBATIM)
    add_dependencies(integration fast-daemon)
else()
    integration_test(fuse "^Test(${mount_pattern})$" "SSHO_TEST_MOUNT=$<TARGET_FILE:ssho-mount>")
    add_dependencies(integration-local ssho-mount)
    add_custom_target(integration
        COMMAND systemd-run --user --wait --pipe --collect -p Delegate=yes
            --working-directory=${PROJECT_SOURCE_DIR} --setenv=SSHO_TEST_CGROUP=${client}
            --setenv=TERM=xterm --setenv=NO_COLOR=1
            ${go_cmd} test -count=1 -tags=integration -timeout=60s
            -run "^Test(ShellCgroup|TerminalSession|TerminalSlowAttach|TerminalWorkerLifecycle)$"
            ./cmd/ssho ./tests/integration
        DEPENDS ssho ssho-pty VERBATIM)
endif()
integration_test(shell "^Test(PlainShellReuse|WindowsWorkerTerminal|WindowsConPTY|WindowsBreakaway)$"
    "SSHO_TEST_CLIENT=${client}" ${shell_env})
