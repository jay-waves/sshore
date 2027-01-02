# shoreFS handoff

## 取舍

- 名字用来找，fid 用来做，qid 用来认，tag 用来答。
- 一次打开，一个 fid。关闭只发 CLUNK，缓冲随请求。
- 按操作组织代码。协议只描述消息，循环只调度工作。
- 用 C++23 协程等待。锁只护共享数据，独立请求各自前行。
- 默认弱一致。写后失效，回填验代，最后一个 Pin 释放对象。
- 一件事留一条路。迁移就删旧路，优化要看往返、拷贝和等待。

## 边界

- shoreFS v9 两端同步升级。OPENAT 可带首读，末段 WRITE 可带回属性，快照随 fid。
- [Mount](mount.md#ownership) 中，关闭即解绑。磁盘读完放 Pin，回包发完还缓冲，撤销根等回包。
- [Tunnel](tunnel.md#ownership) 中，流借用 mux。先停接收，再取消并收齐子任务，最后拆连接。
- Pin 只管借用期。缓存按身份失效，WATCH 按订阅存活，二者都不延长文件寿命。
- 协程在 Capy 启动器内创建。小块随请求回收，大块按并发预算复用。

## 祖先目录的重复查询

Windows Explorer 浏览 100 个文件，三轮路径 GETATTR 可写 1517–1686 次，只读均为 26 次。
第三轮可写仅涉及 19 个路径，前六级祖先占 1242 次，样本文件自身为 0 次。

[路径查询](../mount/mount_attributes.cpp) 已在可写挂载复用成功的 GETATTR，期限 10 ms。
本地变更推进整会话代数，旧回包不得回填。未命中和目录列表仍不缓存。
Windows MSVC Release 下，[solo-ancestors](../tests/benchmarks/mount.cpp) 300 次操作
（100 个文件、六级祖先、三轮）ETW 客户端 GETATTR 从 2100 次降至 106 次。
这是本地管道样本，跨过期窗口会增加请求，仍需复测真实 Explorer。

WALK 和 OPENAT 的属性仍只随 fid 保存。若实测需要进一步减少往返：

- 收敛[现有缓存](../mount/mount_cache.hpp)。dentry 按挂载、父目录身份和子名绑定 qid，
  attrs 单独过期。已打开对象继续用 fid，虚拟祖先由本地挂载表回答。
- WALK 沿途记录 qid，仅末项有属性。OPENAT 和 READDIR 回填已知绑定与属性。
- 只读和可写共用查询路径。可写短期复用，创建、删除、改名、WATCH 和撤销按范围失效，
  回填验代。用同一 Explorer 场景复测，并检查改名替换后新路径与旧 fid 各自指向正确对象。

## 未完

- 文件系统入口同步等待。小读、写和元数据可能阻塞导出循环。
- FUSE 与 WinFsp 的真实目录走 WALK 和 fid，虚拟挂载祖先靠名字枚举。
- 独占写留待跨导出端协调。字节锁不能覆盖别名、替换和既有写句柄。
- 性能判断看 [profiling](profiling.md)，不从代码行数推断。
