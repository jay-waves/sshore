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
  通过参数传目的地和挂载选项，stdin 输入一行凭据。受管模式先回报 prepare、home、root，
  收到 mount 后才启动挂载，成功后返回 ready。
  [Windows](../packaging/windows/msi.yaml) 和 [Linux](../packaging/linux/nfpm.yaml) 已列入两个程序。
- [x] [libssh 客户端](../mount/mount_sftp.cpp) 支持普通文件和目录的基础读写、创建、
  删除、重命名、同步及截断。只读模式拒绝写入。默认可写，包含替换和删除。
- [x] [Linux FUSE3](../mount/mount_linux.cpp) 按目录句柄保存快照，以 cookie 续读，
  支持 READDIRPLUS。旧 lowlevel.h、lowlevel_linux.c、namespace_linux.cpp 和 Go 桥已删。
  [WinFsp](../mount/mount_client_windows.cpp) 在文件上下文保存状态，支持镜像路径。
- [x] [调度器](../mount/mount_scheduler.hpp) 按交互和批量两类 FIFO 交替取得会话。
  大读最多在途 8 × 64 KiB，遇前台等待停止追加，短读后排空已提交回复。
  写入每次确认后让出会话。读等待使用 Corosio 和 Capy，元数据操作仍同步。
- [x] [缓存](../mount/mount_cache.hpp) 仅只读启用。LSTAT（含 ENOENT）与 FSTAT 共用
  4,096 项，TTL 1 秒。目录 128 份、合计 32,768 项，TTL 5 秒。两类合计预算估算 32 MiB。
  容量独立缓存 2 秒。8 个 4–128 KiB 未压缩读窗口及 FSTAT 按句柄匹配，关闭时失效。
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

- [x] 清点 8 处 Go 消费者。server_stdio.go、mount_command.go、stream_test.go 仍用服务端、
  管理名或数据握手。mnt_export.go 仍用 ServeExport。保留 agent、export、protocol、watch_host。
- [ ] mount_watch、mount_end_markers 和 benchmarks/mount 测试仍调用已删除的 OpenClient。
  mount_windows 测试仍用 CheckPlatform、Run 等旧入口，随对应场景迁移。
- [ ] [反向挂载](../cmd/sshore/mnt_export.go) 仍引用已删除的 Config、Run、Lifecycle 等。
  迁移 `mount local[:PATH] HOST`，验证客户端
  daemon 持有任务、对端挂载、根目录限制、只读、排除挂载树、断开和双方清理。
- [x] 直接挂载启动计时覆盖 SSH 解析、认证、准备和 ready，默认一分钟。
  Linux fusermount3 失败返回诊断，保留 worker 和控制通道供重试。
- [ ] 端到端跑 CLI → 账户 daemon → worker → SSH。核对已知主机、身份文件、密钥口令、
  密码失败、启动超时、ready 前取消、异常退出、正常卸载和残留目录。凭据不得进入 argv 或日志。
  仅管理已注册且身份匹配的进程。验证 Windows stdin 生命周期、Linux fusermount3 失败处理。
- [x] worker 用 SFTP REALPATH 解析相对路径、~ 和 ~/，镜像使用解析后的根目录。
  Windows 客户端启用 --windows-paths 时转换绝对盘符路径。
- [x] 受管 worker 在同一 SSH 连接执行 hostname，回报实际对端 IP、REALPATH 主目录和根。
  Go 调用 Mount.Prepare 检查冲突，登记 shell 目的地和 Windows 镜像对应的实际子目录。
  通过主目录识别 Windows 盘符与 UNC 拼写。仅允许 SFTP 的账号无法执行 hostname。
- [ ] 实机核对 home、盘符、UNC、镜像 shell 工作目录、冲突及嵌套替换。
  Linux 默认临时目录，Windows 尝试 Z 至 D。Go CLI 测试当前受缺失的 internal/tun 阻塞。
- [ ] 将旧 live.go 的 LiveOn、暂停、重新连接和停止语义移入原生生命周期。
  当前启动器拒绝 LiveOn。重连校验目的地，旧句柄和缓存不可跨会话复用，不能重放不确定的写。
- [x] 原生客户端组合 SETSTAT/FSETSTAT。SFTP v3 成对更新时间，缺值才查询；
  同时截断且仅设置 atime 时保留截断后的 mtime。处理 Windows 只读位和 Unix 权限。
- [x] 原生探针覆盖打开后改名、原路径被替换、目录时间和只读拒绝。
- [ ] 验证真实 WinFsp 只读位和 FUSE chmod、utimens，补失败后的缓存一致性。
- [x] LLFIO 服务端先完整解码 SETSTAT/FSETSTAT，再设置长度、权限和时间。
- [x] Linux FUSE 与 LLFIO 保留 LSTAT/READDIR 的链接类型，READLINK 返回原始目标。
  WinFsp 对链接显式拒绝，避免按普通文件打开。
- [x] LLFIO 协商 statvfs@openssh.com v2，区分卷剩余空间与当前账户可用空间。
- [x] LLFIO 用 set_append_only 追加，接受 CREAT|EXCL|TRUNC。WinFsp 仅追加句柄传 O_APPEND。
- [x] 禁止覆盖时强制使用 v3 RENAME，覆盖时要求 posix-rename，不删除目标。
- [x] Windows 直接发包验证 LLFIO 根目录容量、排他新建、追加、组合 FSETSTAT 和内容。
  探针验证 v3 RENAME 遇已有目标拒绝、空闲目标成功。
- [ ] 验证 Linux 链接与容量、fsync、并发追加、排他冲突和分类删除。补 Windows 链接、
  特殊文件和错误映射。当前根路径前缀不能充当安全隔离。
- [ ] 将 [服务端](../tests/integration/mount_server_test.go)、[删除](../tests/integration/mount_remove_test.go)
  和 [Windows](../tests/integration/mount_windows_test.go) 场景接到原生进程，验证真实挂载和卸载。

## P1 · 恢复请求并发、缓存和协议优化

- [ ] 对照旧 scheduler.go 和 [请求常量](../internal/mnt/sftp.go)。旧版元数据预留 32，
  ≤4 KiB 读归交互，写归数据。数据窗口从 8 起，无活跃元数据时每完成一窗翻倍至 256，
  新交互请求将窗口重置为 8。原生目前按会话独占，一批期间元数据不能穿插。
  区分总在途预算与单批 8 块约束。比较高延迟吞吐与交互尾延迟后决定并发策略。
- [ ] 恢复排队超时、取消和断连释放，验证授予与取消竞争、两类 FIFO 公平性、连续大写、
  乱序响应、短读缺口、SSH_AGAIN 和超时后请求 ID 清理。禁止多线程同时调用同一 libssh 会话。
- [x] 恢复只读缓存分项预算和 TTL，复用目录项属性。READDIR 让出会话时，同路径请求
  等待同一份结果，超预算列表完整返回。其余元数据查询持有会话直至回填。
- [ ] 单独验证并发目录读取、失败传播和容量往返次数。当前路径查询仅 LSTAT，
  若增加跟随链接的 STAT，须单独分键。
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
  受管探针覆盖 hostname、实际 IP、~ 解析和 mount 确认。另覆盖目录命中、目录项预算与过期、超限不缓存、句柄隔离与关闭失效。
  探针使用本地 Go SSH/SFTP 服务，绕过内核挂载和 daemon。
- 旧构建树若仍指向 native/，从仓库根重新配置。离线复用 libssh 源码时须确认
  [补丁](../cmake/libssh-fsetstat.patch) 中 ssho_rename 和 ssho_fsetstat 均已应用。
- [ ] Linux 使用 linux-x64 和无 .exe 后缀的探针。另测 LLFIO 服务端、真实 FUSE3、
  WinFsp、安装包和完整 CLI。Go 引用清理后恢复全套集成测试。
- [ ] 迁移 [旧基准](../tests/benchmarks/mount_test.go)。固定同一主机、数据集、网络和挂载模式，
  比较旧基线与原生的顺序读写、随机 4 KiB 读、目录遍历、小文件打开、大读并发 STAT。
  分别记录冷热缓存、RTT、吞吐、p50/p95/p99、包数、CPU 和峰值内存。尚无性能等价结论。

## Tunnel · 原生重写（旧 Go 源码基线 7bc2772）

- [x] 删除整个 `internal/tun`，包括 Go eBPF、WinDivert、流转发、包队列和旧包内测试。
  旧实现可用 `git show 7bc2772:internal/tun/client.go` 查阅。保留第三方声明。
- [x] 正向 SSH、WSL 走 [ssho-tunnel](../cmd/sshore/tun_native.go)。Linux 已有
  [C++ eBPF](../tunnel/ebpf_tunnel_linux.cpp)，由 [客户端](../tunnel/tunnel_client.cpp)
  按 --virtual-ip 和 --cgroup-path 创建捕获实例。
- [x] [反向 worker](../tunnel/tunnel_main.cpp) 使用 --mode reverse、--virtual-ip、
  --target-host 和 --protocol 加现有 SSH 参数。单条 SSH exec 启动 Linux capture-v1，
  主机按登录 UID 选择 cgroup，捕获就绪后写 R。客户端读到 R 才向父进程写 READY。
  复用同一条通道跑 Yamux。主机开流，客户端校验协议，目标 IP 只在本地配置。
- [x] 共享 TCP/UDP 握手，30 秒等待建流，目标连接限 5 秒。WinDivert 拒绝或超时释放端口。
- [ ] [客户端 daemon](../cmd/sshore/tun.go) 仍须启动并监管 reverse worker。移除
  [旧 Linux 中转](../cmd/sshore/tun_worker_linux.go) 和 Gob 握手。保留账户注册、身份校验、
  地址冲突检查、启动取消、断线回收和双端任务可见性。无需另设逐流 RPC。
- [ ] Linux 安装脚本只给 ssho 授权，原生捕获需解决 eBPF 权限交接。限制在已认证账户的
  cgroup，避免向可指定任意 cgroup 的通用 SSH 程序授予权限。未编译或端到端验证。
- [ ] 清理失效引用。tunnel_command.go、server_stdio.go、tun.go 的协议和目标检查要保留，
  仅接受非虚拟池内的 IPv4 全局单播或回环目标。替换 wsl_agent.go 的 RelayTCPStream。
  迁移 tunnel_virtual、windivert_windows、stream、tunnel 基准和 scripts/development.go
  的 eBPF 测试入口。重写期间不恢复旧 Go 包。
- [ ] 对照旧优化。127.9.0.0/16 轮转分配，同一资源按传输共享地址，最后一个协议退出才释放。
  DNS 占 TCP 和 UDP，QUIC 占 UDP。捕获线程读不可变路由快照，Linux 按精确目的地更新共享
  cgroup 挂钩，Windows 跨账户保留地址。WinDivert 每批 64 包，流上限 4096。
- [x] UDP 每流最多排队 128 包，QUIC 16 包，满时丢新包。QUIC 入队和写帧前清理
  等待超过 10 ms 的包，已开始写的帧不丢。UDP 空闲 60 秒释放。
- [ ] 对照旧版回复队列、2048 字节小包复用、IPv4 回注预留 28 字节和 TCP 半关闭 60 秒。
  回归批量收发边界、拥塞流隔离和空闲关闭。
