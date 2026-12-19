#include "mount_cache.hpp"

using namespace ssho;

int main() {
    metadata_cache cache;
    auto snapshot = std::make_shared<listing>();
    cache.remember_list("/", snapshot);
    cache.remember("/src2/file", attrs{});
    cache.remember_list("/src2", snapshot);
    cache.remember("/src/tree/deep/file", attrs{});
    cache.remember("/dst/tree/deep/file", std::nullopt);
    cache.remember_list("/src/tree/deep", snapshot);
    cache.remember_list("/dst/tree", snapshot);

    // Moving tree between parents produces two directory notifications.
    cache.invalidate("/src");
    if (cache.find("/src/tree/deep/file") || cache.list("/src/tree/deep") ||
        cache.list("/") || !cache.find("/dst/tree/deep/file"))
        return 1;
    cache.invalidate("/dst");
    if (cache.find("/dst/tree/deep/file") || cache.list("/dst/tree") ||
        !cache.find("/src2/file") || !cache.list("/src2"))
        return 2;
    cache.invalidate("/");
    if (cache.find("/src2/file") || cache.list("/src2"))
        return 3;
    cache.remember_file(&cache, attrs{});
    cache.invalidate({});
    return cache.file(&cache) ? 4 : 0;
}
