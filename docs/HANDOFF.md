# [架构冻结](network.md)后的待办

## SSH 与会话

- 验证 [TCP 和 WSL](../cmd/ssho/server_stdio.go) 上并发 exec、半关闭、取消和退出码互不影响。
- 验证 [PTY worker](../cmd/ssho/pty_worker.go) 崩溃后的恢复和最后一个通道退出后的回收。
- 决定哪些连接需要自动 SSH 探测。TCP 保活无法发现 SSH 进程失去响应。
  旧策略只把有效入站包视为活动，默认空闲 15 秒发探测，三个周期无回复则断开。
  覆盖静默对端和持续传输场景。

## 平台与 PTY

- 验证 [ConPTY](../cmd/ssho-pty/conpty_windows.go) 持续背压下关闭会话和进程树回收。

- 按 [WSL 集成检查](../BUILD.md#wsl-integration) 验证创建、分离、跨登录恢复、列举和停止任务。
  覆盖异常断线、guest daemon 崩溃、缺少 cgroup 授权和安装缺失或版本不兼容。
- 验证 [PTY 事件循环](../cmd/ssho-pty/session.go) 在持续背压下分离和取消通道的行为。
- 在 macOS arm64 上验证 [PTY 子进程回收](../cmd/ssho-pty/terminal_darwin_arm64.go)。
- 对照 Linux
  [会话](../cmd/ssho/session_linux_test.go) 与 [cgroup](../tests/integration/cgroup_linux_test.go) 场景。

## 挂载与隧道

- 在安装后的 Linux 环境验证 eBPF 加载、账户隔离和跨账户占用。检查[反向隧道](network.md)
  启动失败、断线重连和异常退出后，daemon 任务、地址租约与捕获规则是否一起回收。
- 在真实 [WinFsp](../tests/integration/mount_windows_test.go)、FUSE 上验证断流卸载与任务回收，
  并按[原生挂载检查](native-mount.md)验收并发、一致性和性能。
- 通过 [WSL 原生隧道](../tests/integration/vsock_windows_test.go)验证 `READY` 后立即转发。
  使用真实 Linux 捕获器核对反向 SSH 的就绪时序。
- 对照 `7bc2772` 测试慢链路下的拥塞隔离、QUIC 过期丢包和端口回收。
  记录吞吐、排队延迟、丢包数和 CPU，检查单个慢流是否阻塞其他流。
