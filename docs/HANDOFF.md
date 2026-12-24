# 待解决问题与验证

现有分工见[网络架构](network.md)。探索性方案见 [TODO](TODO.md)。

## SSH 与会话

- 验证 [TCP 和 WSL](../cmd/sshore/server_stdio.go) 上并发 exec、半关闭、取消和退出码互不影响。
- 验证 [PTY 共享](../internal/pty/managed.go)、环境隔离、worker 崩溃恢复和最后一个通道退出后的回收。
- 验证指定未加密 Ed25519 和 RSA SHA-2 密钥时能直接签名，加密密钥在服务端接受前保持锁定。
- 决定哪些连接需要自动 SSH 探测。TCP 保活无法发现 SSH 进程失去响应。
  旧策略只把有效入站包视为活动，默认空闲 15 秒发探测，三个周期无回复则断开。
  覆盖静默对端和持续传输场景。

## 平台与 PTY

- 按 [WSL 集成检查](../BUILD.md#wsl-integration) 验证创建、分离、跨登录恢复、列举和停止任务。
  覆盖并发通道、异常断线、guest daemon 崩溃、缺少 cgroup 授权和安装缺失或版本不兼容。
- 将 Linux PTY master 的就绪等待迁到 Corosio `posix_stream_descriptor`，替换原生轮询，
  验证取消和分离时的背压。保留 [终端控制](../pty/posix/local.cpp) 和
  [clone3 进程归属](../pty/posix/terminal_linux.hpp) 的平台实现。
- 核对剩余[进程身份](../common/process.hpp)调用点。macOS arm64 启用原生 worker 前，
  编译 `ssho-darwin-pty` 并验证子进程回收与身份检查。
- 更新 Windows 集成测试，通过当前 worker 覆盖 CorePTY。对照 Linux
  [tmux](../tests/integration/tmux_linux_test.go) 与 [cgroup](../tests/integration/cgroup_linux_test.go) 场景。

## 挂载与隧道

- **隧道**。核对远端 worker 的登记与停止路径。[反向隧道](../cmd/sshore/daemon_resource.go)
  已接入本地任务表，仍需验证启动失败、断线和退出后任务、地址租约与捕获规则共同回收。
- **挂载超时**。[SFTP 请求](../mount/mount_sftp.cpp)的套接字等待期限无法中断
  阻塞的 stdio 读写。让对端停读、停写或取消时都能结束会话并向发起端报告错误。
  结果不明的创建和写入不得重放。

### 验证

- [TCP 半关闭](../tunnel/tunnel_relay.hpp)后验证尾部数据能送达，60 秒超时只回收对应流。
- 挂载的真实文件系统、并发、一致性和性能验证见 [原生挂载检查](native-mount.md)。
- [隧道握手](../tunnel/tunnel_start.hpp)覆盖 SSH 正反向和 Windows 到 WSL。
  检查错误角色、版本不匹配、启动超时、就绪顺序和反向流 ID。
- 在安装后的 Linux 环境验证 eBPF 加载、账户隔离、并发地址分配、协议冲突、
  跨账户占用、断线重连和异常退出后的权限与地址回收。
- 对照 `7bc2772` 测试慢链路下的拥塞隔离、QUIC 过期丢包和端口回收。
  记录吞吐、排队延迟、丢包数和 CPU，检查单个慢流是否阻塞其他流。
