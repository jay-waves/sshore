set(version "$ENV{PACKAGE_VERSION}")
if(NOT version)
    execute_process(COMMAND "${GIT}" describe --tags --abbrev=0
        --match "v[0-9]*.[0-9]*.[0-9]*" --match "o[0-9]*.[0-9]*.[0-9]*"
        --exclude "*-*" --exclude "*+*" OUTPUT_VARIABLE version
        OUTPUT_STRIP_TRAILING_WHITESPACE COMMAND_ERROR_IS_FATAL ANY)
endif()
set(number "(0|[1-9][0-9]*)")
if(NOT version MATCHES "^[vo]?${number}[.]${number}[.]${number}$")
    message(FATAL_ERROR "Invalid release version: ${version}")
endif()
string(REGEX REPLACE "^[vo]" "" version "${version}")
set(ENV{VERSION} "${version}")
file(MAKE_DIRECTORY packages)
if(WIN32)
    set(binary dist/ssho.exe)
else()
    set(binary dist/ssho)
endif()
execute_process(COMMAND "${CMAKE_COMMAND}" -E env "GOWORK=${WORKSPACE}" CGO_ENABLED=0 GOARCH=amd64
    "${GO}" build -trimpath -ldflags "-s -w -X main.version=${version}" -o "${binary}" ./cmd/sshore
    COMMAND_ERROR_IS_FATAL ANY)
if(WIN32)
    execute_process(COMMAND "${GO}" run github.com/jkroepke/msi-builder/cmd/msi-builder@v1.2.0
        build --var "VERSION=${version}" -o "packages/ssho_${version}_windows_amd64.msi"
        packaging/windows/msi.yaml COMMAND_ERROR_IS_FATAL ANY)
else()
    foreach(format deb rpm)
        execute_process(COMMAND "${GO}" run github.com/goreleaser/nfpm/v2/cmd/nfpm@v2.49.0
            pkg --config packaging/linux/nfpm.yaml --packager "${format}"
            --target "packages/ssho_${version}_linux_amd64.${format}" COMMAND_ERROR_IS_FATAL ANY)
    endforeach()
endif()
