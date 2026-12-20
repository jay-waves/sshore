# Mount 与 Tunnel 迁移待办

原生改动尚未完成跨平台编译和联调。构建步骤见 [BUILD.md](../BUILD.md)，
现有行为见 [Mount](native-mount.md) 和 [Tunnel](network.md)。

## Mount

- 正向 `ssho-mount` 执行 `ssho-export`，反向交换角色。共用 [SFTP INIT/VERSION](sftp.md)。
  独立前缀已删除，反向挂载点在文件系统就绪后通过 EXTENDED 上报。
  已删除 Go mnt-export 和双向管道，控制协议升至 6。启动端仍由 Go 守护进程登记。
  补反向远端任务租约和停止入口，核对关闭确认、启动取消、读写超时和远端错误上报。
- [SSH 探针](../tests/integration/mount_native_test.go) 改为启动真实导出，保留请求计数、
  写入失败、断线注入。核对握手、分页预读 ID、并发通知、缓存命中和帧字节计数。
- 已静态迁移 realpath-stat、服务端回复和清理、目录条目属性、句柄时间与权限、
  Windows 容量。删除对应 Go 补丁。核对只读打开后改名再更新时间。
- 验证[根目录隔离](../mount/export_fs.hpp)。覆盖符号链接、重解析点、改名竞态、
  目录句柄和管理目录别名。核对只读、排他创建、并发追加、原子替换和容量。
- 用真实 FUSE 和 WinFsp 核对双端任务登记、重复挂载、盘符、断线重连和空目录回收。
  重连重新校验主机密钥、身份、主目录和根。结果不明的写入和创建不得重放。
- [原生探针](../tests/integration/probes/mount_probe.cpp) 已覆盖 open-stat、合并属性修改、
  按类型删除、整窗 EOF 后追加和目录分页。对应 Go 补丁及旧挂载握手已删除。
- 已删除 Go SFTP 补丁。原生端负责发送、分段写入和[目录通知](../mount/mount_watch.cpp)。
  [Windows 根路径](../mount/windows_root.hpp)支持盘符、UNC 和 WSL。仍需在 Windows
  验证真实共享和长路径。导出始终限于选定根，不提供旧 Go 测试服务的全盘枚举。
- [原生文件操作](../mount/export_fs.hpp) 已接手 Windows 共享打开、只读创建和句柄相对改名。
  Linux 用 renameat2。已删除对应 Go 补丁，待核对长路径、链接本身及打开期间替换。
- [导出端](../mount/export_reads.hpp) 已接手并发 READ，移除 Go ParallelReads 和借用写缓冲补丁。
  现有探针检查客户端有多个在途请求。仍需验证磁盘读取重叠、乱序回复、关闭屏障和异常退出。
- [update-stat](../mount/mount_protocol.hpp) 在同一打开对象上修改并返回属性。核对接口两端的
  时间保留、只读位、改名竞态、仅缩小分配和简单写入的短回复。多步更新不保证回滚。
- 原生请求表、目录限额、调度和分操作统计已静态迁移，删除了 Go packetstream 和准入钩子。
  [传输测试](../tests/native/mount_transport.cpp) 覆盖 ID 回绕、乱序确认、重复回复和写入失败。
  [监听基准](../tests/benchmarks/mount_test.go) 在原生下载期间测量订阅和缓存失效。
  仍需验证目录跨页超限、通知溢出和阻塞 stdio 超时。
- 递归复制迁移后接入原生 match-sha256，验证校验期间的写入和替换。

## Tunnel

- SSH 和 WSL 已静态统一为无参数命令及 [Yamux 首流](../tunnel/tunnel_start.hpp)。
  核对 SYN 紧接请求、拒绝错误角色和版本、启动超时、就绪顺序以及反向流 ID。
- 补远端任务登记。Linux 包已将权限移到 ssho-capture，按进程 UID 选择 cgroup。
  验证部署后的共享库加载、登录账户隔离和权限回收。
- 验证[地址租约](../tunnel/tunnel_pool.hpp)的并发分配、协议冲突、跨账户占用、
  重连原地址和异常退出回收。覆盖 SSH 正反向及 Windows 到 WSL。
- 验证拥塞隔离和端口回收。已覆盖 QUIC 整帧过期和窗口归还，仍需联调慢传输。

## 性能对照

以下列出迁移参数和历史目标，尚未证明原生版本性能等价。Mount 参考 `b20f5ef`，Tunnel 参考 `7bc2772`。

| 项目 | 指标与边界 |
| --- | --- |
| 调度 | 元数据和 ≤4 KiB 读优先，写归数据。最多连续服务 32 个交互请求后让给等待中的数据请求。 |
| 流水线 | 整窗完成时从 2 MiB 翻倍到 16 MiB，交互重置。导出端 256 KiB 块，SSH 最多 256 个请求，stdio 最多 64 个。 |
| 只读缓存 | 属性及 ENOENT 共 4096 项、1 秒。目录 128 份共 32768 项、5 秒。合计 32 MiB，容量 2 秒。 |
| 句柄 | 8 个 4–128 KiB 读窗口。关闭失效。对照 Windows 元数据句柄 64 个、5 秒。 |
| 一致性 | 改名两端、父目录和在途回填都要失效。 |
| 预取 | 访问历史按账户和根隔离，30 天、每批 10 项、并发 4。切换目录取消，前台优先。 |

- [调度器](../mount/mount_scheduler.hpp) 仍需验证大读期间的元数据延迟、短读、
  乱序、超时和取消。核对 [缓存](../mount/mount_cache.hpp) 在改名和重连后的失效。
- [捕获](../tunnel/tunnel_client.cpp) 对照 WinDivert 每批 64 包、4096 流上限。
  UDP 和 QUIC 队列分别为 128 和 16 包，满时丢新包。QUIC 丢弃排队超过 10 ms 的包。
  UDP 空闲和 TCP 半关闭各 60 秒。建流等待 30 秒，目标连接 5 秒。
- 先跑[原生探针](native-mount.md#test-without-mounting)，再固定主机、网络和数据集，
  比较冷热缓存、顺序读写、随机 4 KiB、目录遍历、小文件打开与大读并发 STAT。
  记录 RTT、吞吐、p50/p95/p99、请求数、错误、CPU 和峰值内存。
