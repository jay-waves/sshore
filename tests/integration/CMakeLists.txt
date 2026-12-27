set(bin "${CMAKE_RUNTIME_OUTPUT_DIRECTORY}")
function(integration_test suite pattern)
    add_test(NAME integration-${suite}
        COMMAND ${go_cmd} test -count=1 -tags=integration -run "${pattern}" ./tests/integration
        WORKING_DIRECTORY "${PROJECT_SOURCE_DIR}")
    set_tests_properties(integration-${suite} PROPERTIES LABELS integration
        ENVIRONMENT "SSHO_HOME=${CMAKE_BINARY_DIR}/test-home/${suite};SSHO_ID=;${ARGN}")
endfunction()

file(MAKE_DIRECTORY "${CMAKE_BINARY_DIR}/tmp")
integration_test(tunnel "^Test(Tunnel|WSLVSock)"
    "SSHO_CAPTURE=$<TARGET_FILE:ssho-capture>" "SSHO_FORWARD=$<TARGET_FILE:ssho-forward>")
integration_test(mount "^Test(WindowsExportBoundaries|MountEndMarkers|MountDirectoryWatch|MountWatchResetDuringListing|MountRealPathStat|NativeMount.*|NativeFileServer.*)$"
    "TMP=${CMAKE_BINARY_DIR}/tmp" "TEMP=${CMAKE_BINARY_DIR}/tmp"
    "SSHO_MOUNT_PROBE=$<TARGET_FILE:ssho-mount-probe>" "SSHO_FS_SERVER=$<TARGET_FILE:ssho-export>")

set(pattern "CLI|ServiceProtocol|MountDirectoryWatch|MountWatchResetDuringListing|MountRealPathStat|MountWorkerShutdown|ReverseMountDisconnect")
string(APPEND pattern "|NativeMount.*|NativeFileServer.*|SSHHostCertificateTrust|SSHFileTrust|SSHPublicKeyAuthentication")
if(WIN32)
    string(APPEND pattern "|WindowsWorkerTerminal|WindowsConPTY|WindowsInventoryReadPreservesDatabasePermissions|WindowsBreakaway"
        "|WindowsInstallWaitsForExecutable|WindowsMount.*|WindowsExportBoundaries")
    add_custom_target(fast-daemon
        COMMAND ${go_cmd} build -tags=testclock -o "${bin}/fast-daemon.exe" ./cmd/ssho
        WORKING_DIRECTORY "${PROJECT_SOURCE_DIR}" VERBATIM)
    install(PROGRAMS "${bin}/fast-daemon.exe" DESTINATION . COMPONENT fixture)
    set(shell_env "SSHO_TEST_WINDOWS_CLIENT=${client}" "SSHO_TEST_FAST_DAEMON=${bin}/fast-daemon.exe")
else()
    string(APPEND pattern "|OpenSSH|ShellCgroup|MountEndMarkers")
endif()
integration_test(shell "^Test(PlainShellReuse|WindowsWorkerTerminal|WindowsConPTY|WindowsBreakaway|ServiceProtocol)$"
    "SSHO_TEST_CLIENT=${client}" ${shell_env})

file(WRITE "${CMAKE_BINARY_DIR}/pattern" "^Test(${pattern})$")
set(test_exe "${bin}/integration.test${CMAKE_EXECUTABLE_SUFFIX}")
install(PROGRAMS "${test_exe}" DESTINATION . COMPONENT fixture)
install(FILES "${CMAKE_BINARY_DIR}/pattern" DESTINATION . COMPONENT fixture)
install(TARGETS ssho-mount-probe RUNTIME DESTINATION . COMPONENT fixture)
add_custom_target(integration
    COMMAND ${go_cmd} test -tags=integration -c -o "${test_exe}" ./tests/integration
    WORKING_DIRECTORY "${PROJECT_SOURCE_DIR}" DEPENDS runtime ssho-mount-probe VERBATIM)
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
