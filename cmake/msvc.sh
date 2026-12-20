# Source in Niubash for native x64 builds.
sshore_msvc() {
    local vs vc cmake kits sdk inc lib bin
    vs=$("$SystemDrive/Program Files (x86)/Microsoft Visual Studio/Installer/vswhere.exe" \
        -latest -products '*' -requires Microsoft.VisualStudio.Component.VC.Tools.x86.x64 \
        Microsoft.VisualStudio.Component.VC.CMake.Project -property installationPath) || return 1
    vs=${vs%$'\r'}
    [[ -n $vs ]] || { echo "Visual Studio with x64 MSVC and CMake required" >&2; return 1; }
    vc="$vs/VC/Tools/MSVC/$(<"$vs/VC/Auxiliary/Build/Microsoft.VCToolsVersion.default.txt")"
    cmake="$vs/Common7/IDE/CommonExtensions/Microsoft/CMake"

    kits=$(reg.exe query 'HKLM\SOFTWARE\Microsoft\Windows Kits\Installed Roots' /v KitsRoot10 |
        sed -n 's/.*REG_SZ  *//p')
    kits=${kits//\\//}
    sdk=$(printf '%s\n' "${kits}Lib"/10.*/um/x64/kernel32.lib | sort -V | tail -1)
    [[ -f $sdk ]] || { echo "Windows SDK for x64 required" >&2; return 1; }
    sdk=${sdk%/um/x64/kernel32.lib}
    sdk=${sdk##*/}
    inc="${kits}Include/$sdk"
    lib="${kits}Lib/$sdk"
    bin="$vc/bin/Hostx64/x64;${kits}bin/$sdk/x64;$cmake/CMake/bin;$cmake/Ninja"
    export INCLUDE="$vc/include;$inc/ucrt;$inc/shared;$inc/um;$inc/winrt;$inc/cppwinrt"
    export LIB="$vc/lib/x64;$lib/ucrt/x64;$lib/um/x64"
    export PATH="$bin;${PATH#"$bin;"}"
}
sshore_msvc
