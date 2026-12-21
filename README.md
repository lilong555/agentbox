# AgentBox

[![checks](https://github.com/lilong555/agentbox/actions/workflows/ci.yml/badge.svg)](https://github.com/lilong555/agentbox/actions/workflows/ci.yml)　[补丁验收案例](docs/review.md) · [编程任务](docs/coding.md) · [验证报告](docs/validation.md) · [架构](docs/architecture.md) · [安全模型](docs/security.md) · [部署](docs/deployment.md)

**基于 Go、containerd 和 gVisor 的单机 Agent 安全执行引擎。** Coding Agent 可通过 MCP 读取授权文件、提交编辑、在断网沙箱运行测试。需要持续交互时，可信客户端可使用常驻 Executor 提供的 PTY、WebSocket 和输出回放。服务负责资源准入、网络撤权、凭证代发与故障回收。

## 先看结果

- **突发启动。** 在 WSL2、ptrace、镜像已缓存的环境中，每批同时创建 4 个沙箱。首条命令完成时间 P95 从 native 单路的 **3,014 ms** 降至 OverlayFS 单路的 **748 ms**，四路并行时为 **345 ms**。每种配置 120 次，五种配置共 600 次。
- **资源回收。** 只开放一个名额，让 runsc 启动错误格式的入口文件。基线在第 92 秒仍占用名额。按 Task 状态处理退出等待后，**30/30** 次故障均可立即创建替代实例，失败请求含回滚 P95 为 **312 ms**。
- **仓库修复。** 真实模型通过 MCP 尝试 SWE-bench Lite 中全部 3 个 Flask 任务，每题每种条件各 3 次。只提供 issue 和原始仓库时通过 **0/9**，再提供公开回归测试和用例名时通过 **8/9**。18 次尝试产生了 17 份不同的补丁，重放均复现了补丁摘要与验收结果。详见[实验条件和失败分析](docs/coding.md#在公开项目上验证)。

![单机四请求突发条件下，五种快照与创建并行度配置的首命令完成时间](docs/evidence/startup.svg)

## 快速验证

直接阅读[试跑退出码为 0，为什么补丁仍会被拒绝？](docs/review.md) 其中有两份候选补丁、逐项验收结果和 185 次工具调用的耗时分布。

离线复算只需要 Python 3.10+ 和 make。用浏览器打开生成的报告，可以切换 ptrace 与 KVM、查看故障回收、逐次检查模型调用和源码差异。

```bash
make report          # 复算公开样本并生成 artifacts/agentbox-report.html
```

运行沙箱需要 Linux x86_64 或 WSL2、Cgroups v2、Go 1.25+、Docker、Git 和 curl。实验容器使用 `--privileged` 创建独立的 runsc、CNI 和 Cgroup 层级。请在受控的开发主机运行。Python 示例可使用 uv 或 venv 与 pip。

```bash
make lab             # 准备固定版本的 runsc、containerd、CNI 和 Python 镜像
make coding          # 验证授权、修复、留出检查和 MCP 取消，无需模型密钥
make replay          # 重放 18 份 Flask 编辑记录，首次下载固定版本的公开数据
make demo            # CLI、出站代理和交互式终端
make test check      # Go 竞态、静态和格式检查，Python 评判逻辑测试
make integration     # containerd + runsc Shim 全链路验收
make tasks           # 报表任务和审批对账，需 PostgreSQL 服务端工具
```

[运行更多实验](docs/validation.md#复现) · [运行自己的 MCP 服务](docs/coding.md#接入自己的仓库) · [HTTP 与 WebSocket API](docs/api.md)

## 架构

```mermaid
flowchart LR
  H[可信 Agent Harness] <-->|MCP stdio| M[agentbox-mcp]
  H -->|短期凭据与 Unix UID| T[task-runner]
  T --> DB[(PostgreSQL)]
  M --> D[AgentBox daemon]
  T --> D
  CLI[管理员 CLI] --> D
  D -->|Go SDK| CT[containerd]
  CT --> S[containerd-shim-runsc-v1]
  S --> R[runsc / Sentry]
  D -->|Unix Socket| E[常驻 Executor]
  R --- E
  E --> P[低权限命令 / PTY]
  P --> N[Netstack / CNI / netns]
  N --> F[nftables]
  F --> X[Egress Proxy]
  X --> Q[按沙箱网络策略]
  Q --> W[HTTP / HTTPS]
  Q --> B[限额凭证代发]
  D --> G[Cgroups v2 / Sentry 统计]
```

| 模块 | 关键行为 |
|---|---|
| [创建与资源准入](internal/manager/admission.go) | 预留实例数、内存、CPU 和 PID，排队可取消。创建、停止和清理重试期间保留预算 |
| [运行时](internal/runtime/containerd.go) | containerd 管理镜像、快照、Container 和 Task，官方 runsc Shim 提供 gVisor 隔离。兼容直接 runsc |
| [执行器](internal/executor) | 独立 UID、进程组和后代清理，PTY 调整与断线回放，1 MiB 回放窗口和 32 MiB 单命令输出上限 |
| [出站安全](docs/network-policy.md) | netns、CNI 与 nftables 限制直连，代理进行 DNS、目标 IP、端口与 SNI 校验，撤权时关闭旧连接 |
| [编程任务](internal/coding) | 文件清单和摘要授权，版本化编辑，每次试跑使用新的断网沙箱。独立验收只接收获准编辑 |
| [报表任务](internal/task) | 短期票据、租户与区域授权、断网计算、结果复算、人工审批和投递回执 |
| [观测与恢复](docs/architecture.md) | Prometheus 指标，Cgroup 与 Sentry 双视角统计，OOM、TTL、失败重试和服务重启回收 |

## 用 Agent 生成季度报告

`make tasks` 使用临时 PostgreSQL 和本机 gVisor 实验镜像。它把多个租户、多个区域的合成数据放在同一份 CSV，先按授权筛选输入，再让断网沙箱计算。Runner 复算汇总值，提交报告给主管审批。模拟收件箱在写入后主动断开连接，投递服务按原投递 ID 查回回执。

接入支持 Responses API 的模型时，给示例进程配置 `AGENTBOX_MODEL_URL`、`AGENTBOX_MODEL`、`AGENTBOX_MODEL_KEY`，执行 `bash scripts/task-lab.sh --model`。模型只通过受限接口调用三个工具。具体权限、部署和失败恢复见[任务运行指南](docs/tasks.md)。

## 使用 CLI

按 [部署说明](docs/deployment.md) 启动服务后，管理 API 位于权限 `0600` 的 `/run/agentbox/api.sock`。以下命令由有权访问该 socket 的管理员运行。

```bash
agentbox create --image docker.io/library/python:3.13-slim --network public --memory-mib 512 --cpu-millis 1000 --ttl 1800
agentbox list
agentbox exec SANDBOX_ID -- /usr/local/bin/python3 -c 'print(1 + 1)'
agentbox exec --pty --detach SANDBOX_ID -- /bin/sh
agentbox attach SANDBOX_ID SESSION_ID
agentbox stats SANDBOX_ID
agentbox cancel SANDBOX_ID SESSION_ID
agentbox stop SANDBOX_ID
```

`exec` 默认运行并显示输出，退出时回收该命令会话。`exec --detach` 创建保留会话。`attach` 中按 `Ctrl+]` 断开连接，随后可再次连接并继续使用环境变量和工作目录。PTY 中 `Ctrl+C` 传递给终端前台进程组。普通命令支持独立 stdout/stderr 与退出码。

可信管理程序可通过 [HTTP 与 WebSocket API](docs/api.md) 的 `args` 数组传入命令，使用 `/bin/sh -c` 显式启用 shell 解释。

示例配置使用 `containerd` 后端。创建时 `--image` 选择镜像，省略时使用管理员默认镜像。镜像、解包层和快照由 containerd 管理，状态返回镜像目标 digest。原有配置省略 `runtime_backend` 时使用直接 `runsc` 后端与预备 rootfs。两条路径共享网络与 Executor，具体安装和生命周期约定见 [运行时设计](docs/runtime.md)。

[管理端 Python 示例](examples/agent_tool.py) 展示命令与流式输出。[编程任务示例](examples/coding_agent.py) 使用官方 MCP 客户端。[受限 Agent 示例](examples/sales_agent.py) 使用独立的任务 socket，按模型调用 ID 回填工具结果。

## 四种网络模式

| 模式 | 默认动作 | 适用任务 |
| --- | --- | --- |
| `disabled` | 拒绝全部出站，包括凭证代发 | 离线测试、算法执行、敏感数据处理 |
| `allowlist` | 拒绝，按 allow 规则放行。deny 优先 | 企业 Agent、已知依赖与服务 |
| `public` | 允许公网 HTTP/HTTPS | 通用 Coding Agent、依赖安装、文档查询 |
| `denylist` | 允许公网，按 deny 规则拦截 | 开放开发环境、指定站点封禁 |

```bash
agentbox create --network disabled
agentbox create --network allowlist --allow-domain pypi.org --allow-domain '*.pythonhosted.org'
agentbox create --network public
agentbox create --network denylist --deny-domain example.com --deny-domain '*.example.com'
agentbox network --network disabled SANDBOX_ID
```

示例部署配置采用 `public`。创建请求省略策略时继承管理员配置，空白配置使用空 allowlist。所有模式均经过 nftables 与代理。Public Internet 通过域名访问公网 HTTP 80 / HTTPS 443，涵盖 pip、npm 和 Git HTTPS 使用的网络路径。规则支持 `*.example.com`，匹配各层子域。根域 `example.com` 单独配置。

运行期间可完整替换策略。成功返回前，旧策略的 HTTP 连接池与 CONNECT 隧道会被关闭，进行中的请求可能收到连接中断。包含敏感数据的任务可选择 Disabled 或 Allowlist。完整配置和接口见 [网络策略](docs/network-policy.md)。

## 配置凭证代发

在配置中设置网络策略与固定路由，并在服务环境中提供密钥。

```json
{
  "network_policy": {
    "mode": "allowlist",
    "egress": [{"action": "allow", "target": "api.example.com"}]
  },
  "credentials": {
    "model": {
      "url": "https://api.example.com/v1/chat/completions",
      "method": "POST",
      "secret_env": "MODEL_API_KEY",
      "header": "Authorization",
      "prefix": "Bearer "
    }
  }
}
```

沙箱内通过 HTTP 代理访问 `http://broker.agentbox/model`。代理检查该沙箱策略对真实上游 `api.example.com` 的访问权限，再构造固定请求，仅转发 `Content-Type`、`Accept` 与正文，并注入宿主机凭证。Disabled 会拒绝代发请求。创建参数 `credential_routes` 可为每个沙箱分配路由和调用额度。空数组关闭全部代发，省略时沿用管理员配置的域名授权。详见[凭证授权](docs/network-policy.md#凭证与敏感任务)。

## 项目资料

[运行时设计](docs/runtime.md) · [网络策略](docs/network-policy.md) · [报表与审批](docs/tasks.md) · [实验原始数据](docs/evidence) · [项目简介](docs/resume.md)

AgentBox 使用 [MIT 许可证](LICENSE)。实验中的 Flask 源码与片段沿用 [Pallets 许可证](docs/evidence/coding/FLASK-LICENSE.txt)。
