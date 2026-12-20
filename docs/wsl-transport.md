# WSL 通信设计

WSL2 的目标数据通道是 Hyper-V Socket。Windows 主动连接，Linux 监听一次。
现有 PTY 和 tunnel 继续使用 stdio，直到跨虚拟机验证完成。mount 保留 UNC 路径。

```mermaid
flowchart LR
    D["Go daemon · TaskID"] --> P["ssho-pty"]
    T["ssho-capture"] --> A["WslLaunch"]
    P --> A
    A -->|启动| S["ssho-shell"]
    A -->|启动| F["ssho-forward"]
    P -. "VSOCK · SSH" .-> S
    T -. "VSOCK · Yamux" .-> F
    M["mount DISTRO"] --> U["WSL UNC"]
```

虚线表示待验证的数据通道。每个模块独立拥有进程和协议状态。

## 共享边界

| 层 | 接口 | 职责 |
|---|---|---|
| WSL 启动 | [wsl::launch](../common/windows/wsl.hpp) | 指定发行版、命令和标准句柄，返回进程句柄 |
| 标准流 | [redirect_stdio](../common/windows/pipe.hpp) | 建管道并交付父端，启动后释放子端 |
| PTY | [connect_worker](../pty/native/routes.cpp) | 把已连接的 socket 借给 libssh |
| tunnel | [multiplexer](../tunnel/yamux_stream.hpp) | 接受 Capy Stream 和 cancel() |
| mount | [wsl.MountPath](../internal/wsl/path.go) | 解析并检查目录，返回 UNC |

Go 持有任务标识和附件策略。原生客户端管理子进程、退出等待、超时和取消。
各客户端决定何时释放通信端点。WSL 启动层不感知 SSH、Yamux 或任务类型。

## VSOCK 接入顺序

1. 通过 WslLaunch 启动指定发行版内的服务。服务绑定动态 VSOCK 端口，
   通过独立启动管道交付 VM ID 和端口。诊断只写 stderr。
2. Windows 将 VM ID 和端口映射到 AF_HYPERV 的 VmId 和 ServiceId。
   Linux 使用 AF_VSOCK。VM ID 只标识虚拟机，同一虚拟机可运行多个发行版。
3. PTY 直接让 libssh 使用已连接的 socket，保留发行版对应的主机密钥校验和客户端认证。
   SSH 连接的所有读写由 libssh 驱动。远端 TCP 仍直接连接目标 SSH 服务。
4. tunnel 在 Windows 侧使用独立的 IOCP 完成队列，通过 Capy async_waker
   唤醒协程。Linux 侧用 Corosio posix_stream_descriptor 接管已连接的 fd。
   两端只向 Yamux 提供 read_some、write_some 和 cancel。
5. tunnel 从私有管道迁到共享 VM 端口前，须通过启动通道绑定本次连接并验证双方。
   未完成身份验证前不得处理转发请求。认证失败直接结束，不降级或重放启动命令。

## 切换条件

- Windows 回环已验证 WSASend、WSARecv、IOCP 和 Capy 唤醒。Corosio 的
  tcp_socket 和 local_stream_socket 均拒绝 AF_HYPERV。回环结果不代表 WSL2 可用。
- 验证普通用户权限、服务注册、VM ID 获取、发行版并发、VM 重启及发行版退出。
  验证 libssh 在真实 Hyper-V socket 上的握手、窗口变化、信号和输出排空。
- 异步请求持有缓冲区直到收到完成通知。取消时只对本次已请求取消的操作归类。
  回环实验中 TCP 返回 995，Hyper-V 返回 1236，两者随后均可双向收发。
- 对比 stdio 与 VSOCK 的交互延迟、吞吐、CPU 和取消耗时。
  验证阻塞写、半关闭、对端异常退出和任务回收，再决定默认路由。
