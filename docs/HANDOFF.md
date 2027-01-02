# shoreFS handoff

## 取舍

- 名字用来找，fid 用来做，qid 用来认，tag 用来答。
- 一次打开，一个 fid。关闭只发 CLUNK，缓冲随请求。
- 按操作组织代码。协议只描述消息，循环只调度工作。
- 用 C++23 协程等待。锁只护共享数据，独立请求各自前行。
- 默认弱一致。写后失效，回填验代，最后一个 Pin 释放对象。
- 一件事留一条路。迁移就删旧路，优化要看往返、拷贝和等待。

## 边界

- shoreFS v9 两端同步升级。OPENAT 可带首读，末段 WRITE 可带回属性，属性按对象共享。
- [Mount](mount.md#ownership) 中，关闭即解绑。磁盘读完放 Pin，回包发完还缓冲，撤销根等回包。
- [Tunnel](tunnel.md#ownership) 中，流借用 mux。先停接收，再取消并收齐子任务，最后拆连接。
- Pin 只管借用期。缓存按身份失效，WATCH 按订阅存活，二者都不延长文件寿命。
- 协程在 Capy 启动器内创建。小块随请求回收，大块按并发预算复用。

## 统一挂载模型

只读和可写共用 WATCH、读租约、预读和目录索引。权限由导出端校验。
[缓存](../mount/mount_cache.hpp) 按 attachment 与 qid.path 存对象。每个目录拥有自己的
子名绑定，WALK 回填沿途 qid，READDIR 索引在会话锁外构造。完整路径只用于路由和订阅。
打开实例仅保留 fid、身份和订阅提示。按名查询可复用 100 ms 的属性，句柄查询限 10 ms。
写入按对象失效。改名移动绑定，删除解绑，CLUNK 只关闭打开实例。

[真实挂载测试](../tests/benchmarks/mountfs/workload.go) 在 FUSE 和 WinFsp 上覆盖目录复用、
硬链接、权限及并发读写。[跟踪](profiling.md) 分别统计 GETATTR、WALK 和 CLUNK。
WinFsp 的元数据打开仍会独立发 WALK 和 CLUNK。

## 未完

- READDIR 分页已进入磁盘池。目录打开、小读、写和部分元数据仍可能阻塞导出循环。
- FUSE 与 WinFsp 的真实目录走 WALK 和 fid，虚拟挂载祖先靠名字枚举。
- 独占写留待跨导出端协调。字节锁不能覆盖别名、替换和既有写句柄。
- 性能判断看 [profiling](profiling.md)，不从代码行数推断。
