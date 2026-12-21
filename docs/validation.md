# 验证报告

containerd 后端通过 33 项真实 gVisor 验收，直接 runsc 后端通过 26 项回归验收。两个后端均执行了受限任务、审批与故障对账实验。

原始结果分别位于 [containerd 验收](evidence/integration.json)、[runsc 回归](evidence/integration-runsc.json) 和 [Go 检查记录](evidence/go-checks.txt)。两套报告记录同一交付二进制的 SHA-256。

## 环境

| 项目 | 实测值 |
| --- | --- |
| 验证时间 | 2026-12-21 14:04，Asia/Shanghai |
| 宿主机 | WSL2，`6.18.58.1-microsoft-standard-WSL2`，x86_64 |
| containerd | 2.2.1，通过独立 socket 启动专用测试守护进程 |
| gVisor | `release-20261130.0`，官方 `containerd-shim-runsc-v1` |
| 平台 | ptrace，专用 Docker 实验容器，Cgroups v2 |
| snapshotter | native |
| rootfs | Python 3.13 slim，基础镜像 digest 固定于准备脚本 |
| 网络 | 受控 HTTP/TLS 端点与 OCI Registry，沙箱流量经过 Netstack、CNI、nftables 和代理 |
| 构建 | `CGO_ENABLED=0 go build -trimpath`，Go 1.27.4 |

WSL2 嵌套 systrap 路径遇到 seccomp notify `EBUSY`，Docker 叠加文件系统也无法提供 overlay upperdir。本报告使用 ptrace 与 native；原生 Linux 示例中的 systrap/overlayfs 组合需要在目标机器验收。native 的 snapshot 复制成本计入创建耗时。

## 创建与控制延迟

测试采用相同的 WSL2、ptrace、native、本地缓存镜像和独立实验容器。基线为 `8170c13`，两种构建各运行 5 批，每批做 6 组空闲与并发创建对照。先在 A 开启可持续发请求的会话，观察到 B 写入首个创建记录时，同时在 A 上请求断网、取消、查询和创建一条新命令。每列为 30 个样本，P50 取中位数，P95 取排序后第 29 个值。[测量脚本](../tests/control_latency.py) · [原始样本和构建摘要](evidence/control-latency.json)

| 操作，毫秒 | 基线 P50 | 基线 P95 | 当前 P50 | 当前 P95 |
| --- | ---: | ---: | ---: | ---: |
| 创建 B | 5,839.66 | 5,979.06 | 768.68 | 893.99 |
| A 切换到 disabled | 5,839.50 | 5,980.18 | 11.47 | 15.62 |
| A 取消并删除 sleep 会话 | 5,841.74 | 5,974.80 | 11.75 | 20.59 |
| A 查询状态 | 5,839.56 | 5,970.33 | 0.83 | 1.07 |
| A 执行 /bin/true 并回收会话 | 5,885.61 | 6,040.04 | 15.29 | 20.89 |

断网请求发出约 200 毫秒后，已连接的 WebSocket 让 A 发起一次新的 HTTP 请求。并发组中基线拒绝 0/30，当前拒绝 30/30。两种构建在策略更新成功返回后复查均拒绝 30/30。空闲情况下两种构建的策略更新 P50 分别为 10.88 和 10.43 毫秒。所有实验批次均验证实例资源清理。

管理器用实例锁协调同一沙箱的修改，独立队列限制创建开销。containerd 路径还使用了 [Shim 沙箱进程标注](runtime.md#shim-与启动计时)。通用验收首个实例的 snapshot 与 Container 创建共耗时 657 毫秒，Task 创建和启动为 104 毫秒，就绪检查为 52 毫秒。对照表体现两个机制共同作用下的端到端耗时。

## 受限任务和真实模型

两个后端分别用 PostgreSQL 14.25 跑通 12/12 组合成报表，覆盖负数退款、零基数和环比取整。12/12 组越权与非法参数被拒绝。检查还覆盖输入版本变更、金额错误、输出夹带明细、超限、执行中撤权和重复操作。20 个并发审批请求只生成 1 条批准记录。模拟收件箱接收后丢弃响应，第二次调用按原 ID 查回回执，实际投递 1 次。审批后先撤权时投递 0 次。[测试程序](../tests/task_flow.py) · [工具轨迹与结果](evidence/task-flow.json)

真实模型 `gpt-6-luna` 通过 containerd 后端完成 3 次工具调用，验证 4,096 行授权数据。Q2 为 204,800 元，Q3 为 256,000 元，环比增长 25%。提交复核前已回收计算沙箱。

直接 runsc 的反馈对照使用同一模型和默认采样配置，最大 8 轮，实验并发度为 3。增长、退款、零基数、取整和下降各重复 3 次。后两种任务的提示词要求模型先尝试错误格式或触发异常。模型实际产生的失败次数有所差异，统计以工具轨迹为准。

| 错误反馈 | 正确完成 | 发生过工具错误的任务 | 工具调用总数 | 总 Token | 任务耗时 P50 |
| --- | ---: | ---: | ---: | ---: | ---: |
| 简短失败提示 | 15/15 | 4 | 50 | 27,950 | 10.587 秒 |
| 结构化错误和修正建议 | 15/15 | 4 | 49 | 27,632 | 11.425 秒 |

两种反馈都能支持模型修正。样本量和错误暴露差异限制了对相对效率的推断。

## 通用验收

两种后端共享下列 26 项检查，覆盖正常执行、四种网络模式和异常回收。

| 检查 | 结果 |
| --- | --- |
| 创建沙箱 | 运行时、CNI、资源配置与 Executor readiness 全链路通过 |
| 隔离执行 | `uname` 返回 gVisor；首条命令 UID 10001；stdout/stderr 与退出码正确 |
| 双视角统计 | 宿主机 Cgroup 与 Sentry 统计均有返回 |
| 身份与控制隔离 | 命令 CapEff 为 0，rootfs 写入与控制 socket 访问受限 |
| 网络强制控制 | 公网直连、宿主机非代理端口和元数据地址被拦截，允许的 HTTP/HTTPS 与 broker 成功 |
| PTY 重连 | 变量与工作目录保留，resize 返回正确尺寸 |
| 超时与取消 | 忽略 SIGTERM 的命令在宽限期后终止 |
| 后代回收 | `fork + setsid` 后代随会话结束回收 |
| 输出限额 | 无限输出命令以 `output_limit` 结束 |
| 高频独立调用 | 连续 30 次执行，FD 数量稳定 |
| 持久化 shell | 连续 30 次命令往返，保留原始样本 |
| 正常清理 | netns、Cgroup、nftables、工作区挂载和 IPAM 租约回收 |
| Disabled | HTTP/HTTPS 与 broker 均拒绝，离线命令可执行 |
| Allowlist | 精确域名与多层子域匹配，deny 优先，broker 按真实上游判断 |
| Public Internet | 默认白名单之外的 HTTP/HTTPS 可用，私网及元数据继续拦截 |
| Denylist | 指定精确域名与子域拦截，其余公网放行 |
| 凭证授权 | 空授权、路由额度、更新后剩余额度和撤权保持均通过 |
| 沙箱间隔离 | 本地监听可访问，另一个 public 沙箱直连被拒 |
| 包管理器 | pip 从受控 HTTPS 索引下载 wheel，安装并成功导入 |
| 在线策略更新 | 关闭旧 HTTP 流与 CONNECT，恢复后按新规则访问 |
| CLI 与策略验证 | 创建和在线更新成功，非法策略在分配资源前拒绝 |
| TTL | 自动到期回收 |
| CPU 配额 | 100m 限额下产生真实 CPU throttling |
| OOM | 128 MiB 预算下触发 OOM，状态与回收正确 |
| AgentBox 崩溃恢复 | SIGKILL 后重启，回收遗留沙箱并保留策略记录 |
| CNI 创建失败 | 故障注入后补偿清理，插件恢复后完成回收 |

## containerd 专项验收

| 检查 | 结果 |
| --- | --- |
| Task 与 OCI 资源 | Container 使用 `io.containerd.runsc.v1`；memory、swap、OOM group、CPU 和 PID 限额落到真实 Cgroup |
| 镜像拉取和缓存 | SDK 经 TLS Registry 拉取新引用及专属 layer，解包后的标记文件可读；关闭 Registry 后再次创建成功 |
| 并发创建与停止 | Registry 持续挂起期间另一实例能撤权和执行，3 个并发停止请求取消创建，资源清理通过 |
| containerd 重启 | 守护进程离线期间 Executor 持续可达；重启重新连接 Task，Sentry 统计恢复 |
| Task 退出 | 通过 containerd Kill 终止 Task，Wait/状态检查触发 `runtime_exit` 回收 |
| Task 部分创建失败 | runsc 二进制故障后回收 Container、snapshot、lease 及网络资源 |
| 镜像拉取失败 | 缺失镜像返回失败，实例资源与 lease 回收 |

所有终态实例均检查 containerd Container、Task、snapshot 和 lease 已释放。镜像缓存保留，供后续创建复用。根文件系统只读与凭证隔离也在 containerd 路径实际执行。

Go 测试补充验证 OCI Spec 的资源字段、两后端的根目录与隔离设置、配置兼容、网络策略、DNS、TLS、连接撤销、PTY 背压、取消和描述符回收。

## 延迟样本

| 路径 | containerd + native | 直接 runsc |
| --- | ---: | ---: |
| 通用验收首个沙箱创建，单次 | 881.05 ms | 164.13 ms |
| 30 次独立 Executor 调用，中位耗时 | 9.42 ms | 9.56 ms |
| 运行时 exec，中位耗时 | `ctr tasks exec` 29.12 ms | `runsc exec` 8.22 ms |
| 30 次已存在 PTY 命令往返，中位耗时 | 0.70 ms | 1.26 ms |
| PTY 命令往返 P95 | 1.21 ms | 1.72 ms |

containerd 路径的 30 次独立调用中，管理服务 FD 数量为 11 → 11，直接 runsc 为 10 → 10。受控 TLS Registry 新引用首次创建为 1.72 秒，关闭 Registry 后缓存创建为 0.78 秒。

独立调用包含创建会话、订阅输出与回收；PTY 测量在现有 shell 上发送内建 `printf` 并等待唯一标记；运行时 exec 包含各自 CLI 启动与进程创建。不同路径承担的工作和存储成本不同，样本用于解释当前部署的开销。原始样本和环境信息保存在 JSON 中。

## 复现

```bash
make lab
make test check
make integration
AGENTBOX_LAB_BACKEND=runsc make integration
make tasks
AGENTBOX_LAB_BACKEND=containerd make tasks
bash scripts/benchmark.sh
```

运行生成 `artifacts/integration-containerd.json` 与 `artifacts/integration-runsc.json`，并保留沙箱状态、运行时和 containerd 日志。网络与 Registry 使用固定响应，凭证为合成测试值，证书只在临时实验环境内信任。

`scripts/benchmark.sh` 每批打印 6 组配对数据，可传入已执行 `make lab` 的独立源码目录测量其他构建。真实模型实验的配置和命令见[任务运行指南](tasks.md)。
