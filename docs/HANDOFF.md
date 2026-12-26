# 待解决问题与验证

架构已冻结，分工见[网络架构](network.md)。Go 负责 CLI、守护进程、SSH 和 PTY，
C++ 保留挂载与隧道 worker。[探索性方案](TODO.md) 不纳入本轮收尾。

本轮已通过 Windows x64 预设测试、原生挂载集成、Fedora WSL 的 Go 单测，
以及 [AccountChannels 和 NativePTY](../tests/integration/vsock_windows_test.go)。
下列真实环境和异常路径仍需单独验证。

## SSH 与会话

- 验证 [TCP 和 WSL](../cmd/ssho/server_stdio.go) 上并发 exec、半关闭、取消和退出码互不影响。
- 验证 [PTY 共享](../cmd/ssho/pty_worker.go)、环境隔离、worker 崩溃恢复和最后一个通道退出后的回收。
- 验证指定未加密 Ed25519 和 RSA SHA-2 密钥时能直接签名，加密密钥在服务端接受前保持锁定。
- 决定哪些连接需要自动 SSH 探测。TCP 保活无法发现 SSH 进程失去响应。
  旧策略只把有效入站包视为活动，默认空闲 15 秒发探测，三个周期无回复则断开。
  覆盖静默对端和持续传输场景。

## 平台与 PTY

- Windows 原生 ConPTY 使用 [ReleasePseudoConsole](../cmd/ssho-pty/conpty_windows.go) 跟踪最后一个客户端退出。
  [双实例探针](../tests/integration/probes/conpty_probe.cpp) 检查尺寸隔离与输出 EOF。
  仍需验证持续背压下关闭会话和进程树回收。

- 按 [WSL 集成检查](../BUILD.md#wsl-integration) 验证创建、分离、跨登录恢复、列举和停止任务。
  覆盖并发通道、异常断线、guest daemon 崩溃、缺少 cgroup 授权和安装缺失或版本不兼容。
- 验证 [PTY 事件循环](../cmd/ssho-pty/session.go) 在多通道取消、分离和背压下的行为。
- 在 macOS arm64 上验证 [PTY 子进程回收](../cmd/ssho-pty/terminal_darwin_arm64.go)。
- 对照 Linux
  [会话](../cmd/ssho/session_linux_test.go) 与 [cgroup](../tests/integration/cgroup_linux_test.go) 场景。

## 挂载与隧道

- **隧道**。核对远端 worker 的登记与停止路径。[反向隧道](../cmd/ssho/daemon_resource.go)
  已接入本地任务表，仍需验证启动失败、断线和退出后任务、地址租约与捕获规则共同回收。
- **挂载验证**。反向挂载的 [stdio 超时与取消](sftp.md) 已接入握手和数据传输。
  Windows 的 `integration-mount` 已通过目录订阅、文件尾标记、缓存计数、截断时间、
  打开时的属性和长路径按类型删除测试。该套件只验证原生客户端与导出端。
  仍需在真实 [WinFsp](../tests/integration/mount_windows_test.go)、FUSE 上验证断流卸载与任务回收。

### 验证

- [半关闭测试](../tests/native/tunnel_relay.cpp) 已覆盖双向尾部数据和缩短超时后的流回收。
  仍需在真实 TCP 链路上验证默认 60 秒超时。
- 挂载的真实文件系统、并发、一致性和性能验证见 [原生挂载检查](native-mount.md)。
- [隧道握手](../tunnel/tunnel_start.hpp)覆盖 SSH 正反向和 Windows 到 WSL。
  检查错误角色、版本不匹配、启动超时、就绪顺序和反向流 ID。
- 在安装后的 Linux 环境验证 eBPF 加载、账户隔离、并发地址分配、协议冲突、
  跨账户占用、断线重连和异常退出后的权限与地址回收。
- 对照 `7bc2772` 测试慢链路下的拥塞隔离、QUIC 过期丢包和端口回收。
  记录吞吐、排队延迟、丢包数和 CPU，检查单个慢流是否阻塞其他流。
