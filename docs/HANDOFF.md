# [架构冻结](network.md)后的待办

## SSH 与会话

- 验证 [TCP](../cmd/ssho/server_stdio.go) 上并发 exec、半关闭、取消和退出码互不影响。
  [WSL 集成测试](../tests/integration/vsock_windows_test.go) 已覆盖同一连接上的这些场景。
- 在 Windows 验证共享 PTY worker 崩溃后的恢复和最后一个通道退出后的回收。
  [Linux 集成测试](../cmd/ssho/session_linux_test.go) 已覆盖这两个场景。
- 决定哪些连接需要自动 SSH 探测。TCP 保活无法发现 SSH 进程失去响应。
  旧策略只把有效入站包视为活动，默认空闲 15 秒发探测，三个周期无回复则断开。
  覆盖静默对端和持续传输场景。

## 平台与 PTY

- 验证持续背压下 [PTY](../cmd/ssho-pty/session.go) 分离和本地 worker 取消，以及
  [ConPTY](../cmd/ssho-pty/conpty_windows.go) 关闭后的进程树回收。
  [WSL NativePTY](../tests/integration/vsock_windows_test.go) 已覆盖背压下取消、进程回收和同连接会话隔离。
- 按 [WSL 集成检查](../BUILD.md#wsl-integration) 验证创建、分离、跨登录恢复、列举和停止任务。
  覆盖异常断线、guest daemon 崩溃、缺少 cgroup 授权和安装缺失或版本不兼容。
- 在 macOS arm64 上验证 [PTY 子进程回收](../cmd/ssho-pty/terminal_darwin_arm64.go)。

## 挂载与隧道

- [WinFsp](../mount/windows/winfsp_bridge.cpp) 已验证注册的 2.2 并存实例正在运行的场景。
  在仅安装随包驱动的干净机器上回归，另测升级后注册目录与运行实例不一致的情况。
  其他挂载检查见 [HANDOFF2](HANDOFF2-mount.md)。
- 在安装后的 Linux 环境验证 [反向隧道](network.md) 的 eBPF 账户隔离与就绪顺序，
  检查启动失败、重连和异常退出后 daemon 任务、地址租约与捕获规则是否一起回收。
