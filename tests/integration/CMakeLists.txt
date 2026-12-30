set(bin "${CMAKE_RUNTIME_OUTPUT_DIRECTORY}")
set(test_exe "${bin}/integration.test${CMAKE_EXECUTABLE_SUFFIX}")
add_custom_target(integration-local ALL
    COMMAND ${go_cmd} test -tags=integration -c -o "${test_exe}" ./tests/integration
    WORKING_DIRECTORY "${PROJECT_SOURCE_DIR}" BYPRODUCTS "${test_exe}"
    DEPENDS ssho ssho-mount ssho-export ssho-mount-probe ssho-tunnel-probe ssho-capture ssho-forward VERBATIM)

function(integration_test scope suite pattern)
    add_test(NAME integration-${suite}
        COMMAND "${test_exe}" "-test.run=${pattern}" -test.timeout=90s
        WORKING_DIRECTORY "${PROJECT_SOURCE_DIR}")
    set_tests_properties(integration-${suite} PROPERTIES LABELS "integration;integration-${scope}"
        ENVIRONMENT "SSHO_HOME=${CMAKE_BINARY_DIR}/test-home/${suite};SSHO_ID=;${ARGN}")
endfunction()

file(MAKE_DIRECTORY "${CMAKE_BINARY_DIR}/tmp")
integration_test(local account "^Test(CLI|ServiceProtocol)$" "SSHO_TEST_CLIENT=${client}")
integration_test(local ssh "^Test(PlainShellReuse|SSH.*|NativeCLIFailedLogin)$"
    "SSHO_TEST_CLIENT=${client}")
integration_test(local tunnel "^Test(Tunnel|WSLVSock)"
    "SSHO_CAPTURE_PROBE=$<TARGET_FILE:ssho-tunnel-probe>" "SSHO_FORWARD=$<TARGET_FILE:ssho-forward>")
integration_test(local mount "^Test(NativeMount.*)$"
    "TMP=${CMAKE_BINARY_DIR}/tmp" "TEMP=${CMAKE_BINARY_DIR}/tmp"
    "SSHO_MOUNT_PROBE=$<TARGET_FILE:ssho-mount-probe>" "SSHO_FS_SERVER=$<TARGET_FILE:ssho-export>")

set(mount_pattern "MountCLI|MountWorkerShutdown|ReverseMountDisconnect")
if(WIN32)
    add_custom_target(fast-daemon
        COMMAND ${go_cmd} build -tags=testclock -o "${bin}/fast-daemon.exe" ./cmd/ssho
        WORKING_DIRECTORY "${PROJECT_SOURCE_DIR}" VERBATIM)
    add_custom_target(integration DEPENDS integration-local ssho-pty fast-daemon)
    integration_test(system shell "^Test(WindowsWorkerTerminal|WindowsConPTY|WindowsBreakaway|WorkspaceIdle)$"
        "SSHO_TEST_WINDOWS_CLIENT=${client}" "SSHO_TEST_FAST_DAEMON=${bin}/fast-daemon.exe")
    set(windows_pattern "WindowsInventoryReadPreservesHistoryPermissions|WindowsCopyID|WindowsMount(AttributesAndAllocation)?")
    integration_test(system windows "^Test(${mount_pattern}|${windows_pattern})$"
        "SSHO_TEST_WINDOWS_CLIENT=${client}" "SSHO_TEST_MOUNT=$<TARGET_FILE:ssho-mount>")
else()
    integration_test(system fuse "^Test(${mount_pattern})$"
        "SSHO_TEST_CLIENT=${client}" "SSHO_TEST_MOUNT=$<TARGET_FILE:ssho-mount>")
    add_custom_target(integration
        COMMAND systemd-run --user --wait --pipe --collect -p Delegate=yes
            --working-directory=${PROJECT_SOURCE_DIR} --setenv=SSHO_TEST_CGROUP=${client}
            --setenv=TERM=xterm --setenv=NO_COLOR=1
            ${go_cmd} test -count=1 -tags=integration -timeout=60s
            -run "^Test(ShellCgroup|Workspace|TerminalWorkerLifecycle)$"
            ./cmd/ssho ./tests/integration
        DEPENDS ssho ssho-pty VERBATIM)
endif()
