# 待解决问题与验证

现有分工见[网络架构](network.md)。探索性方案见 [TODO](TODO.md)。

## 会话保护（仅完成 CLI 声明）

[CLI schema](../cmd/sshore/cli_schema.go) 已删除 `detach --persist`，新增 `pin` 和 `unpin`。
两个新命令暂时返回未实现错误。当前普通 detach 仍会永久 pin，attach 后仍保留保护。

目标语义：

- `detach` 和 Ctrl+B d 只提供临时保护，直到下一次 attach 成功。`detach --ttl 2h`
  限制等待接管的时间。接管失败保留临时保护，成功后只解除临时保护。
- `pin [ID] [--ttl DURATION]` 设置独立的显式保护，默认无限期，跨 detach 和 attach 保留。
  两个新命令省略 ID 时都操作当前 shell。
- `unpin [ID]` 只取消显式保护，保留当前连接和已有的 detach 临时保护。
  已连接的 shell 恢复普通断线回收策略。立即终止仍用 `kill`。

后续在 [session](../cmd/sshore/session.go) 中分开管理两类保护，接通命令和控制台，
清理旧的 `--persist` 分支、帮助和审计逻辑，同步 README、会话文档和集成测试。
覆盖重新接管后断线、接管失败、两类保护独立到期和 unpin 后继续使用。

## SSH 与会话

- 验证 [TCP 和 WSL](../cmd/sshore/server_stdio.go) 上并发 exec、半关闭、取消和退出码互不影响。
- 验证 [PTY 共享](../cmd/sshore/pty_worker.go)、环境隔离、worker 崩溃恢复和最后一个通道退出后的回收。
- 验证指定未加密 Ed25519 和 RSA SHA-2 密钥时能直接签名，加密密钥在服务端接受前保持锁定。
- 决定哪些连接需要自动 SSH 探测。TCP 保活无法发现 SSH 进程失去响应。
  旧策略只把有效入站包视为活动，默认空闲 15 秒发探测，三个周期无回复则断开。
  覆盖静默对端和持续传输场景。

## 平台与 PTY

- 按 [WSL 集成检查](../BUILD.md#wsl-integration) 验证创建、分离、跨登录恢复、列举和停止任务。
  覆盖并发通道、异常断线、guest daemon 崩溃、缺少 cgroup 授权和安装缺失或版本不兼容。
- 验证 [PTY 事件循环](../pty/server.cpp) 在多通道取消、分离和背压下的行为，检查 stdio 管道转发的轮询。
- 核对剩余[进程身份](../common/process.hpp)调用点。macOS arm64 启用原生 worker 前，
  编译 `ssho-darwin-pty` 并验证子进程回收与身份检查。
- 对照 Linux
  [会话](../cmd/sshore/session_linux_test.go) 与 [cgroup](../tests/integration/cgroup_linux_test.go) 场景。

## 挂载与隧道

- **隧道**。核对远端 worker 的登记与停止路径。[反向隧道](../cmd/sshore/daemon_resource.go)
  已接入本地任务表，仍需验证启动失败、断线和退出后任务、地址租约与捕获规则共同回收。
- **挂载验证**。反向挂载的 [stdio 超时与取消](sftp.md) 已接入握手和数据传输。
  在真实 WinFsp、FUSE 上验证断流卸载与任务回收。Windows 的目录订阅、文件尾标记、
  缓存计数、截断时间、打开时的属性和按类型删除仍有集成测试失败。

### 验证

- [TCP 半关闭](../tunnel/tunnel_relay.hpp)后验证尾部数据能送达，60 秒超时只回收对应流。
- 挂载的真实文件系统、并发、一致性和性能验证见 [原生挂载检查](native-mount.md)。
- [隧道握手](../tunnel/tunnel_start.hpp)覆盖 SSH 正反向和 Windows 到 WSL。
  检查错误角色、版本不匹配、启动超时、就绪顺序和反向流 ID。
- 在安装后的 Linux 环境验证 eBPF 加载、账户隔离、并发地址分配、协议冲突、
  跨账户占用、断线重连和异常退出后的权限与地址回收。
- 对照 `7bc2772` 测试慢链路下的拥塞隔离、QUIC 过期丢包和端口回收。
  记录吞吐、排队延迟、丢包数和 CPU，检查单个慢流是否阻塞其他流。
