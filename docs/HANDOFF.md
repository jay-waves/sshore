# [架构冻结](network.md)后的待办

## SSH 与会话

- 验证 [TCP 和 WSL](../cmd/ssho/server_stdio.go) 上并发 exec、半关闭、取消和退出码互不影响。
- 验证 [PTY worker](../cmd/ssho/pty_worker.go) 崩溃后的恢复和最后一个通道退出后的回收。
- 指定单个未加密 Ed25519 或 RSA SHA-2 密钥时仍会先询问服务端。
  评估能否直接签名，并同步[认证测试](../tests/integration/ssh_trust_policy_test.go)。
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

- 核对远端 worker 的登记与停止路径。验证[反向隧道](../cmd/ssho/daemon_resource.go)
  启动失败、断线和退出后任务、地址租约与捕获规则共同回收。
- 在真实 [WinFsp](../tests/integration/mount_windows_test.go)、FUSE 上验证断流卸载与任务回收。
- 在真实 TCP 链路上验证[半关闭](../tests/native/tunnel_relay.cpp)后的默认 60 秒超时。
- 挂载的真实文件系统、并发、一致性和性能验证见 [原生挂载检查](native-mount.md)。
- 检查[隧道握手](../tunnel/tunnel_start.hpp)的错误角色、版本不匹配、启动超时、就绪顺序和反向流 ID。
- 在安装后的 Linux 环境验证 eBPF 加载、账户隔离、并发地址分配、协议冲突、
  跨账户占用、断线重连和异常退出后的权限与地址回收。
- 对照 `7bc2772` 测试慢链路下的拥塞隔离、QUIC 过期丢包和端口回收。
  记录吞吐、排队延迟、丢包数和 CPU，检查单个慢流是否阻塞其他流。
