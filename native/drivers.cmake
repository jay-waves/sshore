# Only extract signed driver files. Never execute the upstream installer.
find_program(SEVEN_ZIP 7z REQUIRED)
set(cache "${CMAKE_INSTALL_PREFIX}/driver-cache")
file(MAKE_DIRECTORY "${cache}")
file(DOWNLOAD
    "https://github.com/winfsp/winfsp/releases/download/v2.2/winfsp-2.2.26323.msi"
    "${cache}/winfsp.msi"
    EXPECTED_HASH SHA256=36ce01f9eedbbe6842b7fb4bedc79d7d4f71983e8aceb6877b46a07b331c7e19)
execute_process(COMMAND "${SEVEN_ZIP}" e -y winfsp.msi winfsp_x64.sys
    WORKING_DIRECTORY "${cache}" COMMAND_ERROR_IS_FATAL ANY)
file(INSTALL "${cache}/winfsp_x64.sys" DESTINATION "${CMAKE_INSTALL_PREFIX}")

file(DOWNLOAD
    "https://github.com/basil00/WinDivert/releases/download/v2.2.2/WinDivert-2.2.2-A.zip"
    "${cache}/windivert.zip"
    EXPECTED_HASH SHA256=63cb41763bb4b20f600b6de04e991a9c2be73279e317d4d82f237b150c5f3f15)
set(root WinDivert-2.2.2-A)
file(ARCHIVE_EXTRACT INPUT "${cache}/windivert.zip" DESTINATION "${cache}"
    PATTERNS "${root}/x64/WinDivert64.sys" "${root}/LICENSE" "${root}/README")
file(INSTALL "${cache}/${root}/x64/WinDivert64.sys" DESTINATION "${CMAKE_INSTALL_PREFIX}")
foreach(doc LICENSE README)
    file(INSTALL "${cache}/${root}/${doc}" DESTINATION "${CMAKE_INSTALL_PREFIX}"
        RENAME "WinDivert-${doc}.txt")
endforeach()
