# 尚需实机验证

- 在 macOS arm64 上运行 [PTY 子进程回收测试](../cmd/ssho-pty/terminal_darwin_arm64_test.go)。
- 在 Windows 通过 WSL 登录验证跨登录恢复和安装缺失时的提示。已分别验证 VSOCK 通道和
  guest 内独立客户端的创建、分离、恢复、列举、停止及异常退出。
- 在安装当前版本并授权的 Linux 环境验证[反向隧道](network.md)的 eBPF 账户隔离与就绪顺序，
  检查启动失败、重连和异常退出后 daemon 任务、地址租约与捕获规则是否一起回收。
- [挂载剩余场景](HANDOFF2-mount.md)。
