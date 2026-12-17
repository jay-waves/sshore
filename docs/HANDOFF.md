# Native mount 迁移交接

2026-12-17。基线为 Git `b20f5ef`，下文的原生进度包含该提交之后的工作区改动。
目标是由 CLI 一次拉起独立 C++ worker。Go 负责解析、账户任务和进程生命周期，
libssh 负责 SSH/SFTP，Capy、Corosio 负责异步 I/O，LLFIO 用于原生文件服务端。

**当前状态**：已删 21 个旧文件，约 4,600 行。直接导入有原生入口，功能和性能尚未等价。
用户允许迁移期间 Go 不可编译。不要以恢复旧 Go 客户端或补空实现来消除编译错误。
旧源码可用 `git show b20f5ef:internal/mnt/sftp/cache.go` 查看，替换文件名即可。
下文的优先级是建议顺序。勾选只代表所述范围，未勾选项包含部分完成的工作。

## 已落地的边界

- [x] [启动器](../cmd/sshore/mnt.go) 调用 [ssho-mount](../mount/mount_main.cpp)，
  通过参数传目的地和挂载选项，stdin 输入一行凭据，stdout 返回 ready。
  [Windows](../packaging/windows/msi.yaml) 和 [Linux](../packaging/linux/nfpm.yaml) 已列入两个程序。
- [x] [libssh 客户端](../mount/mount_sftp.cpp) 支持普通文件和目录的基础读写、创建、
  删除、重命名、同步及截断。只读模式拒绝写入。默认可写，包含替换和删除。
- [x] [Linux FUSE3](../mount/mount_linux.cpp) 按目录句柄保存快照，以 cookie 续读，
  支持 READDIRPLUS。旧 lowlevel.h、lowlevel_linux.c、namespace_linux.cpp 和 Go 桥已删。
  [WinFsp](../mount/mount_client_windows.cpp) 在文件上下文保存状态，支持镜像路径。
- [x] [调度器](../mount/mount_scheduler.hpp) 按交互和批量两类 FIFO 交替取得会话。
  大读最多在途 8 × 64 KiB，遇前台等待停止追加，短读后排空已提交回复。
  写入每次确认后让出会话。读等待使用 Corosio 和 Capy，元数据操作仍同步。
- [x] [缓存](../mount/mount_cache.hpp) 仅只读启用。属性含 ENOENT，最多 1,024 路径，
  每路径最多 4,096 字节。目录最多 16 份，每份上限 1,024 项和 64 KiB 名称。
  两者 TTL 均 1 秒。8 个 4–128 KiB 未压缩读窗口按句柄匹配，关闭时失效。
- [x] [LLFIO 服务端](../mount/mount_server.cpp) 可独立运行一条二进制 stdio SFTP v3 会话。
  每会话最多 1,024 个打开文件，请求顺序执行。认证和传输由调用方提供。
  直接导入请求的是远端标准 SFTP 子系统，不能假定已经连接这个服务端。

## pkg/sftp 补丁记录（完整保留 native-mount 的 8 组、10 个提交）

导入点 `72d8b01` 的模块文件与上游 `fe15ddfa6558` 一致。
[临时 Go 补丁](../scripts/patches/sftp.patch) 保存旧消费者需要的差异。
以下为 [native-mount 原记录](native-mount.md#remaining-pkgsftp-work) 的逐项对应及后续验收。
自定义扩展全名为下列短名加 `@jay-waves.github.io`。协商必须针对当前会话。

| 原提交 | 原生进度与待办 |
| --- | --- |
| `40f34f1`, `4d4e659` | 已有会话准入。补逐包统计和工作目录映射，验证相对路径、主目录与错误计数。 |
| `43a2e5f` | 暂缓 end-markers，等两端均支持后协商文件 EOF 和目录结束标记。 |
| `321fb76` | 服务端支持 realpath-stat。客户端仍用 LSTAT 探测根目录，补一次往返取得规范路径与属性。 |
| `8a503e9` | 服务端支持 open-stat。libssh 客户端仍需合并打开与查属性，避免额外 FSTAT。 |
| `bc08a41` | 暂缓 directory-watch 目录订阅和服务端主动失效消息，需先实现异步分流。 |
| `de176f4` | 暂缓 match-sha256，待递归复制迁移到原生传输后再比较文件校验和。 |
| `3016a06`, `9e3c26c` | 前台排队后停止提交后续读，保留单批 8 块上限。补竞争、短读、取消和吞吐回归。 |
| `0ff5162` | 已支持路径和句柄截断。补时间、模式等属性的合并更新。 |

另有独立的 [libssh 0.12.2 补丁](../cmake/libssh-fsetstat.patch)，
由 [CMake](../cmake/Libssh.cmake) 应用，复用 SETSTAT 编码发送二进制句柄 FSETSTAT。
Linux 与 Windows 均已调用。升级 libssh 时验证补丁、符号和重命名后操作原句柄的行为。
原生服务端另有 open-at v1，按目录句柄和子路径打开并返回属性，父目录改名不应改变查找对象。

## P0 · 补齐启动、退出和文件语义

- [ ] 逐一清点 `internal/mnt/sftp` 的剩余消费者。保留 agent.go、export.go、protocol.go、
  watch_host.go 等服务端职责直到对应功能迁完。当前 [反向挂载](../cmd/sshore/mnt_export.go)
  仍引用已删除的 Config、Run、Lifecycle 等。迁移 `mount local[:PATH] HOST`，验证客户端
  daemon 持有任务、对端挂载、根目录限制、只读、排除挂载树、断开和双方清理。
- [ ] 端到端跑 CLI → 账户 daemon → worker → SSH。核对已知主机、身份文件、密钥口令、
  密码失败、启动超时、ready 前取消、异常退出、正常卸载和残留目录。凭据不得进入 argv 或日志。
  仅管理已注册且身份匹配的进程。验证 Windows stdin 生命周期、Linux fusermount3 失败处理。
- [ ] 补回主机名发现、地址和根目录登记、路径冲突检查、远端 home、相对路径、~、盘符、
  UNC、镜像目录和 shell 工作目录映射。当前要求绝对路径，Linux 默认临时目录，
  Windows 尝试 Z 至 D。核对 [路径处理](../cmd/sshore/mnt_launch.go) 与旧 mount.go。
- [ ] 将旧 live.go 的 LiveOn、暂停、重新连接和停止语义移入原生生命周期。
  当前启动器拒绝 LiveOn。重连校验目的地，旧句柄和缓存不可跨会话复用，不能重放不确定的写。
- [ ] 迁移 attributes.go 的组合 SETSTAT/FSETSTAT。SFTP v3 成对更新时间，缺值才查询；
  同时截断且仅设置 atime 时保留截断后的 mtime。处理 Windows 只读位和 Unix 权限。
  覆盖打开后改名、原路径被替换、目录、只读拒绝、失败后的缓存一致性。
- [ ] 对齐 STAT/LSTAT、符号链接和 READLINK、文件类型、容量查询、fsync、追加写、
  排他创建、覆盖与禁止覆盖的 rename、文件与目录分类删除。检查 LLFIO 端 statvfs 支持；
  不支持的语义明确报错，不能先删除目标来模拟替换。当前根路径前缀不能充当安全隔离。
- [ ] 将 [服务端](../tests/integration/mount_server_test.go)、[删除](../tests/integration/mount_remove_test.go)
  和 [Windows](../tests/integration/mount_windows_test.go) 场景接到原生进程，验证真实挂载和卸载。

## P1 · 恢复请求并发、缓存和协议优化

- [ ] 对照旧 scheduler.go 和 [请求常量](../internal/mnt/sftp.go)。旧版元数据预留 32，
  ≤4 KiB 读归交互，写归数据。数据窗口从 8 起，无活跃元数据时每完成一窗翻倍至 256，
  新交互请求将窗口重置为 8。原生目前按会话独占，一批期间元数据不能穿插。
  区分总在途预算与单批 8 块约束。比较高延迟吞吐与交互尾延迟后决定并发策略。
- [ ] 恢复排队超时、取消和断连释放，验证授予与取消竞争、两类 FIFO 公平性、连续大写、
  乱序响应、短读缺口、SSH_AGAIN 和超时后请求 ID 清理。禁止多线程同时调用同一 libssh 会话。
- [ ] 对照旧 cache.go。旧上限为 4,096 元数据、128 目录、32 MiB、32,768 目录项，
  属性 TTL 1 秒、目录 5 秒、容量 2 秒。恢复分项预算、同键请求合并、STAT/LSTAT 分离、
  句柄身份、负缓存、目录属性复用和容量缓存。超大列表可不缓存，不能截断返回结果。
- [ ] 补写入、删除、改名两端及父目录失效，阻止在途旧查询回填。对照旧 metadata_windows.go
  评估 64 个元数据句柄、5 秒 TTL 和关闭时排空。验证热目录、小文件及多线程 WinFsp 行为。
- [ ] 迁移 prefetch.go 和旧启动器的访问历史。旧版保留 30 天，每批最多 10 个候选，
  并发 4。按账户与根隔离，切换目录取消过期批次，前台工作优先，卸载合并增量。
- [ ] 实现 open-stat、realpath-stat 的能力探测和标准 SFTP 路径。
  [规范路径测试](../tests/integration/mount_realpath_stat_test.go) 应检查往返次数。
  已发送的创建操作失败后不得为降级重复创建。
- [ ] 迁移 stats.go 的回调耗时、逐包类型、字节和错误统计。当前 --stats 只有 stat_hits、
  list_hits、read_hits、read_bytes、write_bytes、batches。区分有效载荷与线上字节。
  检查旧包长保护和压缩协商；Snappy 帧互操作测试不代表 SSH 传输已启用压缩。

## P2 · 两端协商及后续消费者

- [ ] [结束标记](../tests/integration/mount_end_markers_test.go) 覆盖双方支持、单方不支持、
  空文件、整块 EOF、空目录和最后一页，核对能否省掉额外请求。
- [ ] [目录通知](../tests/integration/mount_watch_test.go) 对照旧 notify.go 和现有 watch_host.go。
  覆盖注册、主动消息与普通回复交错、重命名、事件丢失后失效、断线重订阅、无扩展时 TTL。
- [ ] 递归复制改用原生传输后，覆盖 SHA-256 相同、不同、读失败、比较期间文件变化。
- [ ] 逐项核对临时补丁里的 localfs 路径、平台元数据、删除、重命名、statvfs 和包流测试。
  所有消费者和测试迁完后再移除 Go 补丁及其构建依赖。

## 验证与性能基线

Windows 已用 PowerShell 导入 MSVC x64，CMake 4.3.1、Ninja 构建三个目标。
本机 Capy 的 Git 更新曾将 Windows 路径转换成 /e/...，配置时直接指定了已下载的
Capy、Corosio 源目录。干净环境的默认预设仍需验证。以下命令在仓库根目录执行。

```sh
cmake --build target/windows-x64 --target ssho-mount ssho-fs-server ssho-sftp-probe
SSHO_SFTP_PROBE="$PWD/target/windows-x64/bin/ssho-sftp-probe.exe" \
  go run ./scripts go test -tags integration tests/integration/mount_native_test.go -v
```

- [x] Windows 原生探针通过 TestNativeMountPipeline 和 TestNativeMountWritesByDefault。
  覆盖重叠读取、EOF、缓存命中、LRU、跨块写入、句柄与路径截断、同步、重命名和清理。
  探针使用本地 Go SSH/SFTP 服务，绕过内核挂载和 daemon。
- [ ] Linux 使用 linux-x64 和无 .exe 后缀的探针。另测 LLFIO 服务端、真实 FUSE3、
  WinFsp、安装包和完整 CLI。Go 引用清理后恢复全套集成测试。
- [ ] 迁移 [旧基准](../tests/benchmarks/mount_test.go)。固定同一主机、数据集、网络和挂载模式，
  比较旧基线与原生的顺序读写、随机 4 KiB 读、目录遍历、小文件打开、大读并发 STAT。
  分别记录冷热缓存、RTT、吞吐、p50/p95/p99、包数、CPU 和峰值内存。尚无性能等价结论。
