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

## OPENAT 与 Pin 生命周期

[OPENAT](sfs.md#serving-requests) 一次 RPC 完成打开、返回属性和可选首读。
[客户端](../mount/mount_file.cpp) 只读且有租约时默认请求 16 KiB，零长度只取属性。
open_reply 和普通 READ 共用 decode_read，收齐后再持会话锁验代、发布缓存。
[服务端](../mount/sfs_session.hpp) 先绑定 fid，返回属性帧或持有 Pin 的 read_job。
首读失败保留属性和 fid，普通 READ 失败返回错误。不要拆成 OPEN、GETATTR 和 READ 三次往返。

- [fid_table::pin](../mount/fid_table.hpp) 按值返回文件引用。CLUNK 立即解绑，已提交的读
  在磁盘任务结束时释放 Pin。输出槽位一直保留到回包写完，慢网络不应延长文件借用期。
- 下一步让异步写、FSYNC、锁和属性操作在准入时取得 Pin，避免工作线程再查 fid 表。
  路径操作需持有目录和根的有效引用，不能跨异步边界借用 location、请求帧或字符串视图。
- 客户端按请求持有目标缓冲和打开实例的有效期。关闭先停止新请求，再收齐在途操作后
  发送一次 CLUNK。WATCH 生命周期独立，缓存只保存身份和值。保留写后失效和回填验代。

## 调度与队头阻塞

1. [导出端](../mount/mount_server.cpp) 的收包协程仍逐个等待打开、目录准备、元数据、
   WRITE、FSYNC、MATCH 和 CLUNK。线程池释放了 Reactor，慢操作仍会挡住下一次收包。
   将解码、准入和执行分开。会话串行维护 fid、版本及依赖，独立任务只接收自有数据和 Pin。
   按文件身份维护写入与 FSYNC 顺序，覆盖硬链接和多个 fid。允许在途读返回旧值。
2. READ、OPENAT 首读和 READDIR 共用 submit 的八个槽位。满槽时收包等待，根撤销还会
   排空全部槽位。改为有界待执行队列，为控制包和元数据保留容量，按根收齐关联任务。
   同时限制请求字节和回包字节，避免把阻塞转成无界排队。
3. [客户端](../mount/mount_session.cpp) 按批尾识别 READ，让前置 FLUSH、WATCH 不再绕过
   读取预算。继续检查大批 WRITE 持有发送锁的时长，测量前台查询在读写负载下的 p99。
   保留同批 WATCH 先于依赖请求发出的顺序。

## 同步路径与 API 收敛

- [rpc::exchange](../mount/mount_loop.cpp) 是 Reactor 上的协程入口，集中超时和失败取消。
  exchange_blocking 仍用信号量桥接会话。先迁移 read_directory 和 load_list，
  再迁移文件及元数据调用。跨挂起点释放会话锁，同步等待最终只留在平台回调边界。
- [目录预取](../mount/mount_directory.cpp) 用 Capy 池的四个任务消费最新批次，等待 RPC
  仍占池线程。把池和任务生命周期移到会话，目录策略只管候选、去重、批次取消。
  用挂载期 RAII 收掉 start_prefetch / stop_prefetch。卸载先取消、收齐，再拆 RPC。
- 客户端读解压和目录解析仍占用接收循环，写压缩在调用线程。先让请求拥有压缩帧和
  目标缓冲，再调度计算，避免池任务同步等待同池子任务。取消也要收齐后再回收缓冲。
- 导出端 ATTACH 的选根及 stat、WATCH 原生注册仍在 Reactor。拆出阻塞准备步骤，
  订阅安装和取消留在循环。反向挂载启动时的同步注册输入另行检查。

验证覆盖首读失败后继续读、READ 与 CLUNK 交错、满槽撤销、换目录取消、断连卸载、
写后失效和跨 fid 的 FSYNC 顺序。用[挂载基准](benchmark.md)对比小文件 p99 与大块吞吐。

## 未完

- FUSE 与 WinFsp 的真实目录走 WALK 和 fid，虚拟挂载祖先靠名字枚举。
- 独占写留待跨导出端协调。字节锁不能覆盖别名、替换和既有写句柄。
- 性能判断看 [profiling](profiling.md)，不从代码行数推断。
