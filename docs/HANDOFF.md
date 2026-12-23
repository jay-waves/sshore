# Mount 与 Tunnel 迁移待办

Go SSH 迁移、认证 RTT 和保活缺口见 [PTY HANDOFF](../pty/HANDOFF.md)。

[WSL 通信设计](wsl-transport.md)定义 VSOCK 接入、进程所有权和跨虚拟机验证范围。

## 功能缺口

- **隧道**。核对远端 worker 的登记与停止路径。[反向隧道](../cmd/sshore/daemon_resource.go)
  已接入本地任务表，仍需验证启动失败、断线和退出后任务、地址租约与捕获规则共同回收。
- **挂载超时**。[SFTP 请求](../mount/mount_sftp.cpp)的套接字等待期限无法中断
  阻塞的 stdio 读写。让对端停读、停写或取消时都能结束会话并向发起端报告错误。
  结果不明的创建和写入不得重放。

## 待验证

- [TCP 半关闭](../tunnel/tunnel_relay.hpp)后验证尾部数据能送达，60 秒超时只回收对应流。
- 挂载的真实文件系统、并发、一致性和性能验证见 [原生挂载检查](native-mount.md)。
- [隧道握手](../tunnel/tunnel_start.hpp)覆盖 SSH 正反向和 Windows 到 WSL。
  检查错误角色、版本不匹配、启动超时、就绪顺序和反向流 ID。
- 在安装后的 Linux 环境验证 eBPF 加载、账户隔离、并发地址分配、协议冲突、
  跨账户占用、断线重连和异常退出后的权限与地址回收。
- 对照 `7bc2772` 测试慢链路下的拥塞隔离、QUIC 过期丢包和端口回收。
  记录吞吐、排队延迟、丢包数和 CPU，检查单个慢流是否阻塞其他流。
