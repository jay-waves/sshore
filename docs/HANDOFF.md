# Mount 与 Tunnel 迁移待办

Go SSH 迁移、认证 RTT 和保活缺口见 [PTY HANDOFF](../pty/HANDOFF.md)。

[WSL 通信设计](wsl-transport.md)定义 VSOCK 接入、进程所有权和跨虚拟机验证范围。

## 建议顺序

1. 先补隧道的远端任务登记，明确断线、取消和停止时谁负责回收资源。
2. 补齐阻塞 I/O 和 TCP 半关闭的超时处理，避免退出时无限等待。
3. 单独测量 Windows 元数据句柄复用和目录预取的收益，再决定是否沿用旧参数。

## 功能缺口

- **隧道**。补远端任务登记和停止路径。让登记、地址租约和捕获规则在启动失败、
  断线及进程退出时共同回收。覆盖 [反向启动](../cmd/sshore/tun_native.go)
  和 [Linux 地址池](../tunnel/tunnel_pool.hpp)。
- **挂载超时**。[SFTP 请求](../mount/mount_sftp.cpp)的套接字等待期限无法中断
  阻塞的 stdio 读写。让对端停读、停写或取消时都能结束会话并向发起端报告错误。
  结果不明的创建和写入不得重放。
- **TCP 半关闭**。[双向转发](../tunnel/tunnel_relay.hpp)在一侧 EOF 后仍会等待另一侧。
  补上旧版的 60 秒等待上限，验证正常尾部数据能送达，超时只回收对应流。
  旧实现见 `7bc2772:internal/tun/relay.go`。

## 待迁移的性能优化

以下参数来自 Go 版本 `b20f5ef`，用于对照测量。

- **[WinFsp 元数据句柄池](../mount/mount_client_windows.cpp)**。
  仅复用查询属性的句柄，旧上限为 64 个、5 秒。比较 OPEN/CLOSE 次数，
  确认改名、替换和过期不会改变在用句柄的身份。参考 `internal/mnt/sftp/metadata_windows.go`。
- **[只读目录预取](../mount/mount_cache.hpp)**。
  按账户和根隔离 30 天访问历史，每批 10 项、并发 4。换目录时取消，前台优先，
  未使用的预取结果先淘汰。参考 `internal/mnt/sftp/prefetch.go`。

在相同主机、数据集和 RTT 下比较冷暖缓存，记录命中率、额外请求、峰值内存及前台 p95 延迟。

## 依赖其他功能的工作

若恢复递归复制，在复制调用方接入 [match-sha256](../mount/export_digest.cpp)。
验证校验期间发生写入或路径替换时不会误跳过复制。普通挂载无需为此计算摘要。

## 待验证

- 挂载的真实文件系统、并发、一致性和性能验证见 [原生挂载检查](native-mount.md)。
- [隧道握手](../tunnel/tunnel_start.hpp)覆盖 SSH 正反向和 Windows 到 WSL。
  检查错误角色、版本不匹配、启动超时、就绪顺序和反向流 ID。
- 在安装后的 Linux 环境验证共享库加载、账户隔离、并发地址分配、协议冲突、
  跨账户占用、断线重连和异常退出后的权限与地址回收。
- 对照 `7bc2772` 测试慢链路下的拥塞隔离、QUIC 过期丢包和端口回收。
  记录吞吐、排队延迟、丢包数和 CPU，检查单个慢流是否阻塞其他流。
