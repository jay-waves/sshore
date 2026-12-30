# ssho-next 交接

目标是在保留 SSH、终端行为和性能的前提下，减少跨进程协议、状态副本和异常路径。
原版 [cmd/ssho](../cmd/ssho) 仍是默认产品。新版是可单独构建的实验入口。
客户端栈版起点为 `f0c23fc4`，树版对照为 `8d9ad532`。先读[使用说明](ssho-next.md)。

## 当前模型

| 位置 | 唯一负责的状态 |
| --- | --- |
| [client.go](../cmd/ssho-next/client.go) | 当前终端的键盘、显示和已确认的前台 ID |
| [domain.go](../cmd/ssho-next/domain.go) | 段内顺序、切分、段间弱返回 ID |
| [workspace.go](../cmd/ssho-next/workspace.go) | ID 到 Shell 的映射、当前所有者、保留和过期 |
| [dispatch.go](../cmd/ssho-next/dispatch.go) | 接入、切换、管理和输入的准入判断 |
| [server.go](../cmd/ssho-next/server.go) | 连接认证、事件串行化和 PTY 事件 |
| [remote.go](../cmd/ssho-next/remote.go) | SSH 登录、原端点校验、心跳和退避 |
| [main.go](../cmd/ssho-next/main.go) | 命令入口、连接；[daemon.go](../cmd/ssho-next/daemon.go) 管理启动和 endpoint |

- daemon 管理分段栈，每个 Shell 恰属一个段。只有段底能是 screen。
  普通 Shell 加入当前段。screen 新开持久段，仅记录调用者 ID，禁止跨段级联。
- A → screen B → C → screen D 对应 [A]、[B,C]、[D]。杀 B 会结束 C。
  D 退出时找不到 C，进入待机页，不跳回 A。若客户端整体断开，则保留 [B,C] 和 [D]。
- 段内终止删除该位置至栈顶的后缀。Detach 切出独立的栈顶，普通 Shell 只保留到
  再次接管或 TTL 到期。同段内显式切回较低位置时，上方后缀独立挂起。
- 接管只允许空闲段的栈顶，不能从另一个前台抽走中间层。普通段可并入当前段，
  screen 段维持独立。弱引用目标不存在或不可用时停止，禁止穿过断点继续查找。
- pslist 仍列平表和总数，标记 screen 和受其保护的 retained 项。pstree 为别名。
  SSH 自动重连认原 daemon 和持久段的前台 ID。按 Ctrl+B l 临时回本机时父连接保留，返回时核对原任务。
- 沿用 [internal/pty](../internal/pty)、[ssho-pty](../cmd/ssho-pty)、
  [internal/ssh](../internal/ssh) 和 [internal/term](../internal/term)。
  Worker 进程隔离、ConPTY 句柄处理和 Linux cgroup 回收先保留。

## 下一轮先做什么

**先验证跨 daemon 的弱返回地址。** 两端可能都有 00000001，地址应包含
machine_id 和 task_id（沿用原版的 28 位随机数和 4 位类型）。客户端保管连接与重连参数。段内所有权只留在对应 daemon。
首个验收场景为本地 A → 远程 B → 本地 C，B 与 A 同号。分离 C 返回 B，
断网恢复 B，退出 B 返回 A。B 已结束或被别人接管时停在断点。
跨主机切换采用 park 和 focus。父连接保留心跳，子会话独占终端。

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
新增命令在 [cli_schema.go](../cmd/ssho-next/cli_schema.go) 注册，帮助与解析共用同一份语法。
远程终端输出已复用 internal/term 的 Snappy 编解码，客户端和 daemon 需同步更新。
旧控制台、全树独占和跨段级联销毁是已决定的差异，不作为待恢复功能。

## 目前的风险和缺口

- 本地和默认 SSH 入口已支持按需启动。认证和 WSL 入口已提取到 internal/sshfront，交互场景待实测。
  endpoint 含凭据，不要记录内容。新旧原型的协议没有版本协商，测试前使用匹配的二进制。
- 服务端事件循环仍同步写客户端、启动 PTY 和采样前台进程。一个慢客户端可能影响其他人。
  先测并发慢读和 pslist 延迟，再决定是否分开 I/O。保持每个连接的输出顺序。
- 已按连接内前台切换序号和任务 ID 拦截迟到输入。A → B → A 的迟到帧、
  接管时断线、过期计时器与重接竞争，尚需故障注入。不要自动重送未确认输入。
- 本地启动目录和环境已随请求传给 Worker。未验证不同客户端的环境隔离、实际跨机广域网、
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
  -run '^(TestWindowsConPTY|TestNextIdle|TestWorkspace|TestNavigation|TestSplit)$' \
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
- [Worker 联调](../cmd/ssho-next/server_test.go) 验证段内独占、级联终止、
  断点不拼接、断开后持久段恢复。[栈测试](../cmd/ssho-next/navigation_test.go)
  验证四个终止位置和切分。go vet 通过。

## 代码和性能对比

按 tokei 的 Go Code 列统计，每个目录排除 `*_test.go`，测试另列。用
`tokei -t Go -f -o json cmd/ssho cmd/ssho-next` 的 reports 按路径汇总。

| 范围 | 生产代码行 | 含义 |
| --- | ---: | --- |
| 原版 cmd/ssho | 11,767 | 包含未迁移功能，只作规模参考 |
| 树版 cmd/ssho-next | 1,103 | 8d9ad532 |
| 栈版 cmd/ssho-next | 1,070 | f0c23fc4，减少 33 行 |
| daemon 分段栈 | 1,099 | 比客户端栈多 29 行，包含 59 行 domain.go |

按同一口径，以原型之前的 `751f0ccf` 和补齐命令执行后的工作树对比。
范围包括两个入口、整个 internal 和 PTY Worker，排除测试及原生代码。

| 目录 | 原型前 | 当前 | 净变化 |
| --- | ---: | ---: | ---: |
| cmd/ssho | 11,767 | 11,143 | −624 |
| cmd/ssho-next | 0 | 2,034 | +2,034 |
| internal | 6,879 | 7,627 | +748 |
| cmd/ssho-pty | 1,621 | 1,627 | +6 |
| 合计 | 20,267 | 22,431 | +2,164 |

internal/account、internal/sshfront 和 internal/shellcmd 各占 131、392、209 行。
旧入口减少的代码大多提取到这些包。双入口并存时，旧入口和共享层合计净增 130 行，
另有新版入口 2,034 行。暂时不能计算同功能精简率。

以后每轮记录提交、已通过的场景、明确删减、生产行数、测试行数和共享包净变化。
同时报告入口目录和整套交付物。移入 internal 的代码计入后者，公共 Worker 只算一次。
只有覆盖相同的功能集合后才计算相对原版的精简率。

性能尚无结论。固定硬件、Go 版本、构建参数、PTY Worker、终端尺寸和网络条件，
分别测冷启动、暖启动、切换、分离重接、按键回显、连续输出、并发慢读和断网恢复。
先热身，再交替执行原版与新版，记录样本量、p50、p95、吞吐、CPU、峰值内存和失败次数。
拆开客户端、daemon 和 Worker，同时报告总量。记录原始数据到 target 下。
按[性能说明](profiling.md)在 Linux 做详细采样，Windows 仅测端到端和进程摘要。
把回归与测量噪声一起报告，性能门槛由实测基线确定。
