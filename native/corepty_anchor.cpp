#define SSHO_COREPTY_BUILD
#include "corepty.h"

// Pull the CoreHost ABI object from the merged static archive and retain its
// exports in ssho-native.dll.
extern "C" __declspec(dllexport) const void *SshoCorePtyAnchor() noexcept
{
    return reinterpret_cast<const void *>(&CorePtyOpen);
}
