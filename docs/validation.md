# AgentBox 验证报告

[**源代码 ce7bc9f**](https://github.com/lilong555/agentbox/tree/ce7bc9fedd16cb313a1dcba9fbdd85aaa4beeddd) · [原始样本](evidence) · [复算脚本](../tests/check_evidence.py) · [编程任务与失败分析](coding.md)

**四请求同时到达时，首条命令完成时间 P95 在 ptrace 上为 345.11 毫秒，在 KVM 上为 426.26 毫秒。** 两项都采用已缓存的 Python 镜像、OverlayFS 与四路创建。每个平台另测四种对照配置，共 1,200 次完整创建、执行和回收。额外的混合负载包含 640 次新建与销毁。

```bash
make evidence    # 用 Python 标准库复算样本、重建源码补丁、核对回收状态和重放记录
make report      # 生成 artifacts/agentbox-report.html 和 artifacts/startup.svg
```

## 环境与口径

2026 年 12 月 21 日在 WSL2 x86_64、Linux `6.18.58.1-microsoft-standard-WSL2`、16 个逻辑 CPU、约 7.35 GiB RAM 上测量。运行时使用 containerd 2.2.1、gVisor `release-20261130.0`、CNI v1.6.2、Cgroups v2 及固定基础镜像的 Python 3.13 slim。Go 1.27.4 以 `CGO_ENABLED=0 go build -trimpath` 构建。可从 JSON 中的 `source_commit` 与 `binary_sha256` 核对记录。

实验在断开外网的临时 Docker 容器中运行。网络用例使用独立网络命名空间内的受控 HTTP、TLS 和镜像仓库。用于验证的 CA 每次生成，完整镜像摘要在各次实验间可不同。每轮性能矩阵使用同一镜像摘要与同一个独立磁盘卷，提前在两个 snapshotter 上解包。WSL2 中的 KVM 和 ptrace 样本各自成组，结果与主机硬件、虚拟化平台、文件系统和具体工作负载相关。

## 突发创建

[实验程序](../tests/startup.py) · [ptrace 样本](evidence/startup.json) · [KVM 样本](evidence/startup-kvm.json)

同一平台内分三个实验块，使用固定随机种子打乱五种配置顺序。每个配置在每块开始时新启 daemon，先单独创建并回收一次，再跑 10 批。每批 4 个线程同时发起请求。各自完成 `POST /v1/sandboxes`、运行 `/bin/true`、接收退出事件和删除命令会话，到这里计为首条命令完成。等 4 个实例全部完成首条命令后并行销毁沙箱。每组 120 个测量样本，预热样本单列。P50 取中位数，P95 取升序第 114 个样本。

![ptrace 首条命令完成时间对照](evidence/startup.svg)

| 平台 | 快照后端 | 创建并行度 | 首命令 P50 / ms | 首命令 P95 / ms | 排队 P95 / ms | 快照阶段 P95 / ms | 完整周期 / 秒 | CPU 毫秒 / 次 |
|---|---|---:|---:|---:|---:|---:|---:|---:|
| ptrace | native | 1 | 1,873.24 | 3,014.23 | 2,295 | 814 | 1.24 | 920.47 |
| ptrace | native | 4 | 1,707.49 | 2,595.89 | 0 | 2,378 | 1.39 | 966.21 |
| ptrace | OverlayFS | 1 | 480.20 | 747.72 | 554 | 22 | 3.91 | 306.13 |
| ptrace | OverlayFS | 2 | 320.12 | 447.21 | 223 | 33 | 5.49 | 303.14 |
| ptrace | OverlayFS | 4 | 290.92 | 345.11 | 0 | 76 | 6.56 | 328.70 |
| KVM | native | 1 | 2,031.15 | 3,461.72 | 2,543 | 959 | 1.09 | 987.70 |
| KVM | native | 4 | 1,695.21 | 2,922.00 | 0 | 2,557 | 1.28 | 948.84 |
| KVM | OverlayFS | 1 | 566.76 | 887.33 | 658 | 22 | 3.41 | 320.69 |
| KVM | OverlayFS | 2 | 401.19 | 572.65 | 274 | 46 | 4.83 | 326.21 |
| KVM | OverlayFS | 4 | 330.17 | 426.26 | 0 | 154 | 5.88 | 326.97 |

完整周期吞吐量为请求总数除以各批从发起到销毁完成的时长之和。CPU 成本读取实验容器的 `cpu.stat`，包含客户端、管理服务、运行时、执行与清理的合计开销。每条记录还提供实例 Cgroup 的 `memory.peak`。快照阶段包含 Container 元数据和 snapshot 的准备。分段使用整毫秒，0 表示低于一个计时单位。各阶段分位数独立计算。

### 存储与并发的取舍

- **存储开销。** 预热实例运行首条命令后，通过 `ctr snapshots usage -b` 采集活动快照占用。ptrace 单路的三个观察中，native 中位数为 129,282,048 字节、5,640 个 inode，OverlayFS 的独立写层为 16,384 字节、5 个 inode。共享镜像、内容存储和工作目录另计。
- **并发代价。** 保持 native，将并行度从 1 调至 4，排队时间下降，快照阶段 P95 同时升至 2,378 ms。OverlayFS 四路的首命令 P95 更低，每次实验容器 CPU 成本相对单路从 306.13 增至 328.70 ms。示例部署选择四路，低容量主机可以通过 `create_concurrency` 限制同时启动的任务。
- **准入与回收。** 每块检查预留量、活跃快照、Task、Container、lease、netns、IPAM、防火墙、Cgroup 和挂载。终态历史上限为 256。五种配置所有实验块均通过清理检查。实验仅覆盖本机固定请求批次，完整周期吞吐反映该负载下的测量结果。

### 常驻命令与新建沙箱混跑

[ptrace 样本](evidence/soak.json) · [KVM 样本](evidence/soak-kvm.json)

每个平台保持一个常驻沙箱。每批在发出 4 个创建请求的同时，另向常驻沙箱提交一次独立 `/bin/true`。共 80 批，四路创建，使用 OverlayFS。常驻调用包含建立会话、读取退出事件与回收会话。每批仅探测一次，覆盖轻量交互与突发创建同时发生的情形。

| 平台 | 新建且回收 | 常驻命令 P50 / ms | 常驻命令 P95 / ms | 新实例首命令 P95 / ms | 完整周期 / 秒 |
|---|---:|---:|---:|---:|---:|
| ptrace | 320/320 | 12.31 | 15.24 | 319.18 | 6.60 |
| KVM | 320/320 | 7.00 | 10.58 | 365.55 | 6.26 |

## 单槽启动失败与恢复

[故障程序](../tests/start_failure.py) · [基线三次独立实验](evidence/rollback-control.json) · [连续 30 次故障与补位](evidence/rollback.json) · [Shim 与删除路径](runtime.md#退出与恢复)

**触发场景。** 入口文件格式错误、镜像与二进制架构不匹配或运行时初始化失败，都可能导致 Task 已创建而初始进程尚未成功启动。测试只注入错误格式的入口文件，单个名额、ptrace、OverlayFS。故障次数是主动注入的样本量，部署中的发生频率取决于入口更新和主机配置。

**调用链。** 在故障现场，根 Task 最初仍为 Created 且具有 PID。Shim 在 Start 成功后才启动等待协程。调用 `WithProcessKill` 时若先等退出事件，Kill 返回 NotFound 后也可能继续等待。45 秒清理上下文耗尽后，后续 CNI 操作也超时，实例进入 `cleanup_failed`。监控会重试，旧路径每次又等待同一通知。运行时适配器对 Created 直接发送全进程终止信号，对 Stopped 进入删除，运行中的进程仍使用 Kill 和 Wait。containerd 在实际删除前复查状态。

| 条件 | 请求返回 | 替换回正确入口后 | 资源结果 |
|---|---|---|---|
| [5fa6e53](https://github.com/lilong555/agentbox/tree/5fa6e53ed5ea2442947fa17c55430838998a79b1)，3 个独立实验容器 | 45.16、45.20、45.26 秒 | 3/3 返回 429 | 每次第 92 秒仍有 STOPPED Task 和 netns |
| [ce7bc9f](https://github.com/lilong555/agentbox/tree/ce7bc9fedd16cb313a1dcba9fbdd85aaa4beeddd)，1 个容器连续 30 次 | 含回滚 P50 284.61 ms、P95 312.04 ms | 30/30 返回 201，P95 189.02 ms | 30 次失败实例和替代实例均通过清理检查 |

### 资源竞争与清理重试

[测试代码](../tests/admission.py) · [OverlayFS 记录](evidence/integration-overlayfs.json)

将总预算设为 1 GiB、2,000m CPU、512 PID。24 个请求同时申请 512 MiB、1,000m 和 256 PID，2 个获准，22 个收到 HTTP 429。另以不同请求组合分别触发 CPU 和 PID 上限。暂停提供 CNI 插件后停止第一个实例，清理失败时名额仍占用，同机另一实例可以继续执行。恢复插件后后台重试完成，替代请求成功，最终三项预留量和实例数全部归零。

## 并发创建期间的控制延迟

[原始时序](evidence/control-latency.json) · [测试程序](../tests/control_latency.py)

在 WSL2、ptrace 和 native 环境中，每个构建运行 5 批，每批 6 组空闲与并发对照。在 A 保持 WebSocket，观察到 B 的创建记录后，在 A 同时发起策略替换、取消、查询和新命令。以下均为并发组 P95，单位毫秒，每列 30 次。实验使用对应提交的完整配置，结果同时包含实例锁拆分、Shim 初始进程标注和就绪检查等因素。

| 操作 | [8170c13](https://github.com/lilong555/agentbox/tree/8170c13344a11f952e1c78d04378aa6d89cdab70) | 5fa6e53 | ce7bc9f |
|---|---:|---:|---:|
| B 创建 | 5,979.06 | 893.99 | 1,141.35 |
| A 切换为 disabled | 5,980.18 | 15.62 | 13.62 |
| A 取消并删除 sleep 会话 | 5,974.80 | 20.59 | 17.20 |
| A 查询状态 | 5,970.33 | 1.07 | 1.15 |
| A 独立执行并回收会话 | 6,040.04 | 20.89 | 20.44 |

策略请求发出约 200 ms 后，通过原 WebSocket 请求 HTTP，三组分别拒绝 0/30、30/30、30/30。策略成功返回后均拒绝 30/30。当前构建的空闲策略更新 P50 为 10.61 ms，并发组为 10.82 ms。B 的创建尾延迟存在波动，当前构建的 P95 高于 5fa6e53。

## 模型工具与独立验收

在提交前的最后一条试跑命令返回 0 的 14 次尝试中，6 次未通过独立验收。按补丁摘要去重后为 5/13。详见[两份 Flask 补丁的对照、用例结果与耗时](review.md)。[KVM 复验](evidence/coding/kvm.json)采用 [defe298](https://github.com/lilong555/agentbox/tree/defe298ca2b90312a93dd02e3ecb1f0df33c1b6b) 与 OverlayFS，编程演示释放 6 个实例，两组重放分别释放 15 个实例。

[编程任务](coding.md)采用官方 MCP SDK。SWE-bench Lite 的 3 个 Flask 任务在两种可见信息条件下各运行 9 次，完整修复分别为 0/9 和 8/9。共 185 个 MCP 工具调用返回结构化结果。每个候选补丁在新沙箱重验。18 份编辑记录对应 17 份不同补丁。重放的补丁摘要、通过数和失败清单全部一致。模型采集与独立重放使用各自的构建，完整摘要和口径见[编程任务记录](coding.md#在公开项目上验证)。

[取消样本](evidence/coding/demo.json) 等到命令写出启动标记后发送 MCP `notifications/cancelled`，从发出通知到检查实例和相关资源释放，30 次 P50 为 301.42 ms，P95 为 593.15 ms。此处含 Docker 查询、轮询和资源核查，上一节的取消只删除一个会话。

## 报表任务与审批对账

两个后端分别用 PostgreSQL 14.25 跑通 12/12 组合成报表，覆盖负数退款、零基数和环比取整。12/12 组越权与非法参数被拒绝。检查还覆盖输入版本变更、金额错误、输出夹带明细、超限、执行中撤权和重复操作。20 个并发审批请求只生成 1 条批准记录。模拟收件箱接收后丢弃响应，第二次调用按原 ID 查回回执，实际投递 1 次。审批后先撤权时投递 0 次。[测试程序](../tests/task_flow.py) · [工具轨迹与结果](evidence/task-flow.json)

真实模型 `gpt-6-luna` 通过 containerd 后端完成 3 次工具调用，验证 4,096 行授权数据。Q2 为 204,800 元，Q3 为 256,000 元，环比增长 25%。提交复核前已回收计算沙箱。

直接 runsc 的反馈对照使用同一模型和默认采样配置，最大 8 轮，实验并发度为 3。增长、退款、零基数、取整和下降各重复 3 次。后两种任务的提示词要求模型先尝试错误格式或触发异常。模型实际产生的失败次数有所差异，统计以工具轨迹为准。

| 错误反馈 | 正确完成 | 发生过工具错误的任务 | 工具调用总数 | 总 Token | 任务耗时 P50 |
| --- | ---: | ---: | ---: | ---: | ---: |
| 简短失败提示 | 15/15 | 4 | 50 | 27,950 | 10.587 秒 |
| 结构化错误和修正建议 | 15/15 | 4 | 49 | 27,632 | 11.425 秒 |

两种反馈都能支持模型修正。样本量和错误暴露差异限制了对相对效率的推断。

## 真实运行时验收

| 平台 | 运行时与存储 | 检查数 | 独立命令 P50 | 现有 PTY P50 / P95 | 运行时 exec P50 |
|---|---|---:|---:|---:|---:|
| ptrace | [containerd / native](evidence/integration.json) | 41 | 10.71 ms | 0.82 / 1.32 ms | 40.66 ms |
| ptrace | [containerd / OverlayFS](evidence/integration-overlayfs.json) | 41 | 10.04 ms | 1.11 / 1.45 ms | 37.15 ms |
| KVM | [containerd / OverlayFS](evidence/integration-kvm.json) | 41 | 4.05 ms | 0.30 / 0.46 ms | 30.43 ms |
| ptrace | [直接 runsc](evidence/integration-runsc.json) | 31 | 13.19 ms | 0.85 / 1.36 ms | 10.75 ms |

独立命令是在现有实例上创建会话、订阅输出并回收，共 30 次。PTY 测量在同一个 shell 上发送内建 `printf` 并等待标记，共 30 次。运行时 exec 测量各后端的 `ctr tasks exec` 或 `runsc exec`，包括 CLI 启动，共 10 次。各路径提供的交互语义不同。直接 runsc 在本次独立命令对照中耗时更低。

| 验收主题 | 检查内容 |
|---|---|
| 执行与进程 | 低权限 UID、工作区上传、受保护的 socket、PTY 重连与 resize、超时、进程组、脱离会话的后代、输出限额和 FD 回收 |
| 网络与凭证 | 四种策略、直连拦截、私网与元数据防护、同机沙箱隔离、代理安装受控依赖、额度、撤权与策略在线替换 |
| 资源与恢复 | 双视角统计、TTL、CPU throttling、真实 OOM、守护进程崩溃重启、CNI 回滚、并发预算、清理重试与补位 |
| containerd 专项 | OCI 资源生效、同镜像 3 请求只解析 1 次、挂起拉取期间创建缓存镜像、镜像缓存、并发停止、服务重连、Task 退出和创建各阶段故障回滚 |

WSL2 中 systrap 在设置 seccomp notify 时返回 `EBUSY`。runsc 外层错误显示 `out of memory`，实际 `oom_kill=0`。失败状态和资源回滚已复核。平台选择需要结合目标主机，以上通过数只涵盖表中配置。

[Go 检查](evidence/go-checks.txt)覆盖竞态、静态分析和格式检查。另在 Linux ARM64 的容器中运行[12 个测试包](evidence/arm64.json)，45 个顶层 Go 测试各重复三轮，135 次通过。ARM64 使用交叉编译的测试程序，完整的 gVisor 实验使用 x86_64。

## 复现

```bash
make report
make lab
make test check
make coding
make replay
make integration
AGENTBOX_LAB_SNAPSHOTTER=overlayfs make integration
AGENTBOX_LAB_PLATFORM=kvm AGENTBOX_LAB_SNAPSHOTTER=overlayfs make integration
AGENTBOX_LAB_BACKEND=runsc make integration
make tasks
AGENTBOX_LAB_BACKEND=containerd AGENTBOX_LAB_SNAPSHOTTER=overlayfs make tasks
bash scripts/benchmark-startup.sh
AGENTBOX_SOAK=80 bash scripts/benchmark-startup.sh
AGENTBOX_LAB_PLATFORM=kvm bash scripts/benchmark-startup.sh
AGENTBOX_LAB_PLATFORM=kvm AGENTBOX_SOAK=80 bash scripts/benchmark-startup.sh
AGENTBOX_TRIALS=30 bash scripts/benchmark-rollback.sh
bash scripts/coding-lab.sh --cancel-rounds 30
bash scripts/benchmark.sh
```

`make evidence` 直接复算随仓库提供的样本。实机脚本保留在 `artifacts/` 下的独立实验目录，终端会输出本次路径。启动和故障脚本还会复制一份最近结果至 `artifacts/startup.json`、`artifacts/rollback.json`。实验容器使用单独的 containerd 和临时卷，脚本结束后销毁。跨版本复测可把另一个源码检出目录作为 `scripts/benchmark-rollback.sh` 的第一个参数。旧基线出现 429 时会继续观察，完成一次故障的资源状态记录后终止该实验容器。

`scripts/benchmark.sh` 每批打印 6 组配对数据，连续运行 5 批可以得到表中的样本量。KVM 命令需要可用的 `/dev/kvm`。PostgreSQL 实验需要普通用户身份和本机服务端工具。运行环境与权限见[部署文档](deployment.md)。
