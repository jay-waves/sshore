# 挂载验证

- [真实挂载](../tests/integration/mount_native_test.go)覆盖反向挂载断线、持续写入时卸载、
  中断追加写和重连身份检查。[根目录重叠](../cmd/ssho/daemon_tasks_test.go)在守护进程层验证。
- [Windows](../tests/integration/mount_windows_test.go)对照底层文件检查只读属性和分配空间，
  支持在 UNC 共享上复跑长路径与管理目录过滤。运行方式见[挂载验证](mount.md#verification)。
- [通知探针](../tests/mount/watch_probe.cpp)覆盖跨目录改名、预取切换和负缓存。
  [测试通道](../tests/integration/mount_watch_test.go)在目录回复前注入溢出重置事件。

UNC 实测使用本机 SMB 和 WSL 共享。两者均拒绝创建符号链接，重解析点在本地 NTFS 上验证。
重连测试验证原账户失效后拒绝认证，无法识别服务端将同名账户重新映射到另一用户的情况。
