# Mount 与 tunnel 原生重写

## 当前主链与剩余迁移

- 正向由 daemon 启动 ssho-mount，使用 SSH 的 SFTP 子系统。反向由客户端 daemon
  持有 SSH 和控制流，远端服务启动 ssho-mount --stdio HOST，直接传递 SFTP 数据。
  [流适配](../cmake/libssh-stream.patch) 复用 libssh 请求表。控制协议版本为 5，两端同步升级。
  本轮未编译、未测试。旧依赖缓存需要应用新增补丁。
- [反向导出](../cmd/sshore/mnt_export.go) 已启动 ssho-export。Go 保留 SSH、控制和流转发。
  [文件访问](../mount/export_fs.hpp) 通过根句柄约束路径。待实机验证重解析点、链接、改名竞态、
  排除 n 和 .ssho、只读、创建权限、追加和容量。原 Go 文件服务已移除。
  internal/mnt 还负责 daemon 冲突判断、shell 路径映射和文件名校验，不能直接删除。
- 反向流补阻塞读写超时、启动取消、控制流断开、错误上报和卸载失败重试。
  核对 stderr 就绪通知、双端任务登记、空目录回收、Windows 盘符、Linux 重复挂载。
- 已移除 mnt-agent 和未使用的原生挂载握手。旧协议、Snappy、监听仅供测试夹具参考。
  迁移依赖 OpenClient、Run、CheckPlatform 的旧场景与基准后删除 tests/internal/mountfixture。
- Windows shell 固定使用 ssho-native.dll 的 CoreHost PTY，移除系统 ConPTY 回退。
  保留匿名管道供 daemon 非阻塞读写，CoreHost 在 CreateProcess 前复制控制端句柄；
  job object 通过进程线程属性列表原子绑定，关闭 job 负责整棵子进程回收。
- 隧道按 ssho-capture 和 ssho-forward 分工。核对 SSH、WSL 和安装路径、协议掩码、
  远端就绪、取消和重连。反向 daemon 已接 ssho-forward。旧 Go 捕获实现、数据面测试、
  基准和 scripts/development.go 对已删除 internal/tun 的编译入口已清理。
  SSH 双向每次连接都先等远端 R（30 秒），再进入 Yamux。WSL 传递所选协议。
  Go 启动两类 worker 后最多等一分钟接收 READY，失败取消并回收。尚未联调。
  [地址池](../tunnel/tunnel_pool.hpp) 恢复 b20f5ef 的轮转、协议共享和释放规则。
  反向捕获在 R 后附网络序 16 位地址编号，重连要求原地址。Windows 用全局事件保留地址。
  补远端任务登记，验证跨账户冲突、并发启动和异常退出。
  复核 Linux 安装路径和捕获权限。

## 必须保留的语义

- Linux 的同一主机共享 `~/n/<hostname>`。子树只挂一次，路径保留完整远端层级。
  已有父挂载拒绝重复和子挂载。新父挂载等待旧子挂载退出。同名异机、路径类型
  不一致、不相交的根都拒绝。仅清理本次创建且仍为空的目录。
- Windows 从 Z 到 D 选盘。镜像保留盘符和 UNC 路径，合成父目录不可修改。
  shell 目的地落在实际子树。重连校验主机密钥、身份、home 和根，重建句柄与缓存。
- 启动超时涵盖解析、认证和就绪。取消、断线、暂停、恢复、卸载失败和重试分别验收。
  反向操作由客户端账户持有。验证根隔离、排除挂载树、只读和两端退出。
- 写入默认开启。覆盖排他创建、并发追加、fsync、链接、容量、分类删除和权限。
  句柄改名后 FSETSTAT 仍指向原文件。覆盖只用原子重命名，禁止先删除目标。
  [文件服务](../mount/mount_server.cpp) 只在已授权根目录下执行相对操作。

## Mount 性能基线

以下数字用于对照实测。历史参考为 `b20f5ef`，原生实现进度见
[调度器](../mount/mount_scheduler.hpp)、[缓存](../mount/mount_cache.hpp)
和 [SFTP 请求](../mount/mount_sftp.cpp)。

| 项目 | 指标与边界 |
| --- | --- |
| 调度 | 元数据预留 32，≤4 KiB 读优先，写归数据。空闲整窗完成时从 8 翻倍到 256，交互到达重置为 8。 |
| 流水线 | 单批 8 × 64 KiB。前台排队时停止追加。排空短读、乱序、超时和取消请求。单会话串行调用 libssh。 |
| 只读缓存 | 属性及 ENOENT 共 4096 项、1 秒。目录 128 份共 32768 项、5 秒。合计 32 MiB，容量 2 秒。 |
| 句柄 | 8 个 4–128 KiB 读窗口。关闭失效。对照 Windows 元数据句柄 64 个、5 秒。 |
| 一致性 | 改名两端、父目录和在途回填都要失效。 |
| 预取 | 访问历史按账户和根隔离，30 天、每批 10 项、并发 4。切换目录取消，前台优先。 |

每个会话独立协商扩展。核对 realpath-stat、open-stat、end-markers、
directory-watch 和 match-sha256。关注节省的往返、空目录与整块 EOF、通知丢失、
断线重订阅和校验期间文件变化。扩展不可用时走标准 SFTP，已发送的创建不能重放。
区分有效载荷、线上字节和实际压缩协商。核对包长限制及每会话 1024 个打开文件的上限。

## 优化依据和可追溯记录

可用 `git show b20f5ef:internal/mnt/sftp/cache.go` 查阅旧行为。下列提交保留设计依据，
表中的实现状态按原生组件分别记录。直接挂载使用标准 SFTP，不能假设对端提供自定义扩展。

导入点 `72d8b01` 的模块文件与上游 `fe15ddfa6558` 一致。
[临时 Go 补丁](../scripts/patches/sftp.patch) 保存旧消费者需要的差异。

自定义扩展全名为下列短名加 `@jay-waves.github.io`。协商必须针对当前会话。

| 原提交 | 优化用途与原生进度 |
| --- | --- |
| `43a2e5f` | 暂缓 end-markers，等两端均支持后协商文件 EOF 和目录结束标记。 |
| `321fb76` | 两端接通 realpath-stat v1。解析根时复用返回属性，绝对路径无需解析时仍用 LSTAT。 |
| `8a503e9` | 只读挂载接通 open-stat v1，按句柄缓存属性。可写挂载和创建仍走标准 OPEN。 |
| `bc08a41` | 暂缓 directory-watch 目录订阅和服务端主动失效消息，需先实现异步分流。 |
| `de176f4` | 暂缓 match-sha256，待递归复制迁移到原生传输后再比较文件校验和。 |
| `3016a06`, `9e3c26c` | 前台排队后停止提交后续读，保留单批 8 块上限。补竞争、短读、取消和吞吐回归。 |

另有独立的 [libssh 0.12.2 补丁](../cmake/libssh-fsetstat.patch)，
由 [CMake](../cmake/Libssh.cmake) 应用，复用 SETSTAT 编码发送二进制句柄 FSETSTAT。
Linux 与 Windows 均已调用。升级 libssh 时验证补丁、符号和重命名后操作原句柄的行为。
原生服务端另有 open-at v1，按目录句柄和子路径打开并返回属性，父目录改名不应改变查找对象。

### 延迟、吞吐与一致性

- 大读容易占满高 RTT 链路，导致目录浏览和小文件打开等待。预留元数据槽位，
  交互到达时缩窗，避免一味增大吞吐窗口。当前原生实现按会话独占，
  批内尚不能穿插元数据。写入每次确认后让出会话，READDIR 在条目间让出。
- 排队超时和取消须覆盖刚获准执行的竞态。短读后排空在途回复，检查乱序、缺口、
  SSH_AGAIN 和请求 ID 回收。重连不重放结果不明的写入。
- LSTAT 与按句柄匹配的 FSTAT 共用预算。跟随链接的 STAT 必须单独分键。
  失效后阻止旧查询回填。
- Windows 热目录和小文件场景对照元数据句柄复用，关闭时排空。预取按访问历史
  合并增量，切换目录取消旧批次，避免后台流量挤占交互请求。
- open-stat 和 realpath-stat 省去额外属性查询。统计真实往返，覆盖空文件、整块 EOF、
  空目录和末页。目录通知与常规回复交错时按类型分流，丢事件或断线后重新校准缓存。
- 记录回调耗时。用服务端 --stats 核对请求类型、字节与错误。Snappy 帧互操作通过不能证明传输启用了压缩。

### 文件语义与失败边界

- 验证真实 WinFsp 只读位和 FUSE chmod、utimens，补失败后的缓存一致性。
- 实机核对暂停、重连和卸载失败后的重试。检查卸载后目录残留、断线重订阅、
  高并发追加、Windows 特殊文件及错误映射。

## Tunnel 性能基线

历史参考为 `7bc2772`。对照 [捕获与转发](../tunnel/tunnel_client.cpp)
及 [Yamux](../tunnel/yamux.cpp)。

- 127.9.0.0/16 轮转，同资源共享地址，最后一个协议退出释放。DNS 占 TCP 和 UDP，
  QUIC 占 UDP。Windows 跨账户保留地址。Linux 只授权已认证账户的 cgroup。
- 捕获读不可变路由快照，按精确目的地更新挂钩。WinDivert 每批 64 包，流上限 4096。
- UDP 队列 128 包，QUIC 16 包，满时丢新包。QUIC 清除超过 10 ms 的排队包，
  已开始写入的帧必须完成。UDP 空闲和 TCP 半关闭各 60 秒。
- 复用 2048 字节小包，IPv4 回注预留 28 字节。验证拥塞隔离、回复队列和端口释放。
- 反向捕获就绪后才报告 READY。单条 SSH 通道复用 Yamux，目标地址留在客户端。
  建流等待 30 秒，目标连接 5 秒。

### 捕获与回压

单条 SSH exec 启动 Linux ssho-capture，按登录 UID 选择 cgroup。主机先写 R，
客户端再报告 READY，避免路由尚未生效就放行流量。主机开流，客户端校验协议。
目标仅允许虚拟池外的 IPv4 全局单播或回环地址。拒绝或超时要归还 WinDivert 端口。
QUIC 在入队和写帧前都检查时效，避免拥塞恢复后发送已过期的数据。
验证双端任务可见性、跨账户冲突和断线回收。限制 eBPF 授权范围，避免给可任选
cgroup 的通用 SSH 进程授予捕获权限。

## 验收

先跑[原生探针](native-mount.md#test-without-mounting)，再用真实 FUSE、WinFsp、
SSH 和 WSL 验证任务登记、路径、断线、取消和清理。固定主机、网络、数据集和模式，
比较冷热缓存、顺序读写、随机 4 KiB、目录遍历、小文件打开与大读并发 STAT。
记录 RTT、吞吐、p50/p95/p99、包数、错误、CPU 和峰值内存。尚未证明性能等价。

Windows 原生探针已覆盖流水线、默认写入及断线重建。探针使用本地 SSH/SFTP 服务，
绕过内核挂载和 daemon。确认命中、目录项预算与过期、超限不缓存、句柄隔离、
关闭失效、实际 IP 和主目录解析。离线复用 libssh 时核对 ssho_rename、
ssho_fsetstat 和 ssho_path_stat 三个补丁符号。Linux 探针使用 linux-x64 和无 .exe 后缀的路径。

```sh
cmake --build target/windows-x64 --target ssho-mount ssho-export ssho-sftp-probe
SSHO_SFTP_PROBE="$PWD/target/windows-x64/bin/ssho-sftp-probe.exe" \
  go run ./scripts go test -tags integration tests/integration/mount_native_test.go -v
```
