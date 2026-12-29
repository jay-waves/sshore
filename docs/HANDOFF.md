# ssho-next 交接

目标是在保留 SSH、终端行为和性能的前提下，减少跨进程协议、状态副本和异常路径。
原版 [cmd/ssho](../cmd/ssho) 仍是默认产品。新版是可单独构建的实验入口。
栈版起点为 `f0c23fc4`，树版对照为 `8d9ad532`。先读[使用说明](ssho-next.md)。

## 当前模型

| 位置 | 唯一负责的状态 |
| --- | --- |
| [client.go](../cmd/ssho-next/client.go) | 当前终端的导航顺序、键盘和显示 |
| [workspace.go](../cmd/ssho-next/workspace.go) | ID 到 Shell 的映射、当前所有者、保留和过期 |
| [dispatch.go](../cmd/ssho-next/dispatch.go) | 接入、切换、管理和输入的准入判断 |
| [server.go](../cmd/ssho-next/server.go) | 连接认证、事件串行化和 PTY 事件 |
| [remote.go](../cmd/ssho-next/remote.go) | SSH 登录、原端点校验、心跳和退避 |
| [main.go](../cmd/ssho-next/main.go) | 命令入口、daemon 启动、endpoint 文件 |

- 新 ID 收到 ready 后压栈，已有 ID 截回原位置。退出销毁会话，分离只解除归属。
  两者都弹栈。返回时跳过已消失或正被占用的 ID。栈空时本地回到 Enter 待机页。
- 每个 Shell 最多一个前台。后台 Shell 可由其他客户端按 ID 接管。
  原客户端退出只清理仍归它所有的普通 Shell。访问历史不决定进程寿命。
- screen 只保护本会话。普通 Shell 分离后保留至下次接管或 TTL 到期。
  例如 A → B → C 中分离 C，再打开 D，当前栈为 A → B → D，C 可独立接管。
- `pslist` 显示扁平状态和总数。`pstree` 暂作别名。产品若要显示来源，可做只读记录，
  不用来源决定接管、回收或权限。
- 当前栈仅覆盖单个 daemon。SSH 自动恢复只针对前台 screen，使用原端点和完整 ID。
  显式分离不会触发自动恢复。客户端进程重启后没有导航历史。
- 沿用 [internal/pty](../internal/pty)、[ssho-pty](../cmd/ssho-pty)、
  [internal/ssh](../internal/ssh) 和 [internal/term](../internal/term)。
  Worker 进程隔离、ConPTY 句柄处理和 Linux cgroup 回收先保留。

## 下一轮先做什么

**先把客户端导航项从单个 ID 扩展为目标连接加 ID。** 两个 daemon 都会分配
00000001。直接拼接当前的整数栈会把不同主机上的 Shell 当成同一个。
把连接身份和重连参数留在客户端，服务端仅处理本 daemon 的 ID。
首个验收场景为本地 A → 远程 B → 本地 C，B 与 A 同号。分离 C 返回 B，
断网恢复 B，退出 B 返回 A。B 已结束或被别人接管时可安全退回 A。
这个场景跑通后再定跨主机协议。

| 顺序 | 迁移范围和原版入口 | 完成标志 |
| --- | --- | --- |
| 1 | [路由](../cmd/ssho/ssh_task.go)、[启动](../cmd/ssho/hosted_start.go) | 跨主机同号隔离，取消或启动失败不丢原 Shell |
| 2 | [本地启动](../cmd/ssho/local_shell.go)、[daemon](../cmd/ssho/daemon.go) | 按需启动、并发首启、工作目录和环境、崩溃后重启均有测试 |
| 3 | [认证](../cmd/ssho/ssh_connection.go)、[SSH 入口](../cmd/ssho/server_stdio.go) | 首次信任、加密密钥、交互认证、拒绝及普通 SSH 回退可对照 |
| 4 | [终端](../cmd/ssho/client_terminal.go)、[会话](../cmd/ssho/session.go) | 粘贴、全屏、resize、重绘、退出码、慢读和大输出与原版对照 |
| 5 | [任务](../cmd/ssho/daemon_tasks.go)、[清单](../cmd/ssho/inventory.go) | ID 前缀、历史、定位和关闭确认统一，保留原版危险操作保护 |
| 6 | [挂载](../cmd/ssho/mnt.go)、[隧道](../cmd/ssho/tun.go) 和 WSL | 原生 Worker 不重写，原有启动、租约、清理和集成场景通过后再切默认入口 |

每轮先列出准备消除的旧状态、消息和失败分支。已独立的实现直接复用。
两边都需要的代码提取到 internal，避免从 main 包复制整条调用链。
CLI 扩展前先收敛[命令定义](../cmd/ssho/cli_schema.go)，帮助与解析共用同一份语法。
旧控制台、全树独占和级联销毁是已决定的差异，不作为待恢复功能。

## 目前的风险和缺口

- 新版需要先启动 daemon，SSH 需要远端 endpoint 路径、已信任主机和非交互认证。
  endpoint 含凭据，不要记录内容。新旧原型的协议没有版本协商，测试前使用匹配的二进制。
- 服务端事件循环仍同步写客户端、启动 PTY 和采样前台进程。一个慢客户端可能影响其他人。
  先测并发慢读和 pslist 延迟，再决定是否分开 I/O。保持每个连接的输出顺序。
- 当前按 ID 拦截迟到输入。同一会话在 A → B → A 后再次出现的旧帧、
  接管时断线、过期计时器与重接竞争，尚需故障注入。不要自动重送未确认输入。
- 原型启动目录和环境来自 daemon。未验证不同客户端的环境隔离、实际跨机广域网、
  Linux 和 WSL。当前不能替代原版或直接切换发布目标。

## 构建与验收

遵守 [AGENTS.md](../AGENTS.md) 和 [BUILD.md](../BUILD.md)。Windows 用 Niubash，
不启动其他 shell。若生成的 Ninja 规则经 cmd.exe，使用下面相同的 Go 构建参数。
在仓库根目录运行，盘符按工作区调整。

```bash
source cmake/msvc.sh
cmake --preset ssho
cmake -E env CGO_ENABLED=0 go build -o target/ssho/bin/ ./cmd/ssho-next ./cmd/ssho-pty
export CGO_ENABLED=0
export SSHO_TEST_NEXT=E:/sshore/target/ssho/bin/ssho-next.exe
export SSHO_TEST_WINDOWS_CLIENT="$SSHO_TEST_NEXT"
go test -tags integration -count=1 -timeout 105s -v \
  -run '^(TestWindowsConPTY|TestNextIdle|TestWorkspace|TestNavigation)$' \
  ./tests/integration ./cmd/ssho-next
go vet -tags integration ./cmd/ssho-next ./tests/integration
```

原版对照在独立终端用相同源码构建 `./cmd/ssho`，清除 SSHO_TEST_NEXT，
将 SSHO_TEST_WINDOWS_CLIENT 指向原版 ssho.exe，运行 TestWindowsConPTY。
各组隔离 SSHO_HOME。不要在个人正在使用的 daemon 上执行关闭测试。

栈版实测通过的范围如下。

- [原版 ConPTY 场景](../tests/integration/client_windows_test.go) 中的尺寸变化、
  断线保留、进程查询、分离重接、切换返回和确认关闭。新版分支改用静态待机页及快捷键。
  旧命令控制台用例不适用。快速 daemon 心跳用例跳过，未验证旧协议。
- [真实前端](../tests/integration/next_windows_test.go) 验证分离后新建和重接、
  待机页重启，以及本机 SSH 测试服务强制断开 TCP 后恢复原 ID 和进程状态。
- [Worker 联调](../cmd/ssho-next/server_test.go) 验证前台独占、后台转移、
  忙碌跳过、普通会话回收和 screen 不继承。[栈测试](../cmd/ssho-next/navigation_test.go)
  验证回退、去重和空栈。go vet 通过。

## 代码和性能对比

按 tokei 的 Go Code 列统计，每个目录排除 `*_test.go`，测试另列。用
`tokei -t Go -f -o json cmd/ssho cmd/ssho-next` 的 reports 按路径汇总。

| 范围 | 生产代码行 | 含义 |
| --- | ---: | --- |
| 原版 cmd/ssho | 11,767 | 包含未迁移功能，只作规模参考 |
| 树版 cmd/ssho-next | 1,103 | 8d9ad532 |
| 栈版 cmd/ssho-next | 1,070 | f0c23fc4，减少 33 行 |
| 其中 workspace.go | 272 → 197 | 客户端增加了导航逻辑，要看总量 |

以后每轮记录提交、已通过的场景、明确删减、生产行数、测试行数和共享包净变化。
同时报告入口目录和整套交付物。移入 internal 的代码计入后者，公共 Worker 只算一次。
只有覆盖相同的功能集合后才计算相对原版的精简率。

性能尚无结论。固定硬件、Go 版本、构建参数、PTY Worker、终端尺寸和网络条件，
分别测冷启动、暖启动、切换、分离重接、按键回显、连续输出、并发慢读和断网恢复。
先热身，再交替执行原版与新版，记录样本量、p50、p95、吞吐、CPU、峰值内存和失败次数。
拆开客户端、daemon 和 Worker，同时报告总量。记录原始数据到 target 下。
按[性能说明](profiling.md)在 Linux 做详细采样，Windows 仅测端到端和进程摘要。
把回归与测量噪声一起报告，性能门槛由实测基线确定。
