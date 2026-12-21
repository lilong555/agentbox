# AgentBox

基于 containerd 与 gVisor 的单机 AI Agent 安全执行引擎。containerd 管理 OCI 镜像、rootfs snapshot 与 Container/Task，runsc Shim 负责运行时适配，gVisor 提供安全隔离。AgentBox 协调生命周期、强制出站网络、凭证代发和资源治理；沙箱内常驻 Executor 提供流式命令、持久化 PTY 与重连。

在 WSL2、ptrace、native snapshotter 的 30 组实测中，使用已缓存镜像创建沙箱的中位耗时为 **769 毫秒**。创建期间对另一沙箱执行断网和命令取消，P95 分别为 **15.62 毫秒**和 **20.59 毫秒**。可用 `bash scripts/benchmark.sh` 复测。[实验条件与原始数据](docs/validation.md)

```mermaid
flowchart LR
  A[Agent Harness] -->|任务凭据与 Unix UID| T[task-runner]
  T -->|任务与回执| DB[(PostgreSQL)]
  T -->|管理 Unix Socket| D[agentbox daemon]
  CLI[管理员 CLI] --> D
  D -->|Go SDK| T[containerd Image / Snapshot / Container / Task]
  T --> S[containerd-shim-runsc-v1]
  S --> R[runsc / Sentry]
  D -->|受保护的 Unix Socket| E[常驻 Executor]
  R --- E
  E --> P[低权限命令 / PTY]
  P --> N[gVisor Netstack]
  N --> C[CNI ptp / Network Namespace]
  C --> F[nftables]
  F --> X[Egress Proxy]
  X --> Q[每沙箱 Network Policy]
  Q --> W[HTTP / HTTPS 公网目标]
  X --> B[固定路由凭证代发]
  D --> G[Cgroups v2 / Sentry stats]
```

| 能力 | 实现 |
| --- | --- |
| 受限工具 | 独立任务 socket、短期凭据、租户与区域校验、断网 Python、结果复算、审批和模拟投递对账 |
| 镜像与运行时 | containerd Go SDK；镜像拉取和缓存；Snapshotter；runsc Shim；Task 退出事件和守护进程重连 |
| 隔离执行 | runsc `network=sandbox`；只读根文件系统；每个会话独立 UID；空工作进程 capabilities；`noNewPrivileges` |
| 网络控制 | CNI `ptp` + `host-local`；每沙箱独立 netns/veth；nftables 默认拦截该接口的直连与转发，仅开放指定代理端口 |
| 网络策略 | Disabled / Allowlist / Public Internet / Denylist；精确域名与子域通配符；按沙箱配置、查询和在线替换，回收旧策略连接 |
| 地址安全 | 所有联网模式统一拦截私网、回环、链路本地和元数据地址；DNS 全结果校验；固定解析 IP 建连；HTTPS CONNECT 校验 TLS SNI |
| 凭证隔离 | 宿主机代发固定 HTTPS 请求，支持按沙箱授权路由、限制次数和在线撤权 |
| 资源限制 | 通过 OCI Spec 交给 runsc 应用内存、swap、OOM group、CPU、PID 限额；256 MiB 工作区；命令期限与输出配额 |
| 双视角监控 | 宿主机 Cgroup 内存、CPU throttling、任务数、OOM；Task Metrics 经 runsc Shim 提供 Sentry 内部统计 |
| 交互执行 | WebSocket / NDJSON 输出；PTY resize；重连游标；1 MiB 回放缓冲；32 MiB 单命令输出限额；输入与输出写入期限 |
| 生命周期 | 状态落盘后分配资源；失败回滚；清理失败重试；TTL；OOM 标记；启动时回收遗留沙箱；单目录进程锁 |

## 快速验证

环境使用 Linux x86_64 / WSL2、Go 1.24.3+、Docker、curl 和 make。实验容器拥有独立网络命名空间、Cgroup 命名空间与 containerd 守护进程，`--privileged` 用于容器内部创建 runsc、网络与资源层级。

```bash
make lab              # 准备固定版本的 containerd、runsc、CNI 和测试镜像
make test check       # 竞态检测、静态检查、格式检查
make integration      # 完整的真实 gVisor 验收
make demo             # 在独立容器中演示 CLI 和 PTY
make tasks            # 合成数据、断网计算、审批和丢响应对账，需本机 PostgreSQL 服务端工具
bash scripts/benchmark.sh  # 测量并发创建期间的撤权和取消延迟
AGENTBOX_LAB_BACKEND=runsc make integration  # 直接 runsc 后端回归
```

验收输出位于 `artifacts/integration.json`，包含运行环境、二进制 SHA-256、每项检查和原始延迟样本。可提交的参考结果位于 [验证报告](docs/validation.md)。

实验环境默认 `ptrace`，适配当前 WSL2 的嵌套 seccomp 条件。原生 Linux 示例配置采用 `systrap`，可通过 `AGENTBOX_LAB_PLATFORM=systrap make integration` 验证对应环境。平台由配置显式指定；启动失败会触发资源回收。

## 用 Agent 生成季度报告

`make tasks` 使用临时 PostgreSQL 和本机 gVisor 实验镜像。它把多个租户、多个区域的合成数据放在同一份 CSV，先按授权筛选输入，再让断网沙箱计算。Runner 复算汇总值，提交报告给主管审批。模拟收件箱在写入后主动断开连接，投递服务按原投递 ID 查回回执。

接入支持 Responses API 的模型时，给示例进程配置 `AGENTBOX_MODEL_URL`、`AGENTBOX_MODEL`、`AGENTBOX_MODEL_KEY`，执行 `bash scripts/task-lab.sh --model`。模型只通过受限接口调用三个工具。具体权限、部署和失败恢复见[任务运行指南](docs/tasks.md)。

## 使用 CLI

按 [部署说明](docs/deployment.md) 启动服务后，管理 API 位于权限 `0600` 的 `/run/agentbox/api.sock`。以下命令以有权访问该 socket 的管理员身份运行：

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

`exec` 默认运行并显示输出，退出时回收该命令会话。`exec --detach` 创建保留会话；`attach` 中按 `Ctrl+]` 断开连接，随后可再次连接并继续使用环境变量和工作目录。PTY 中 `Ctrl+C` 传递给终端前台进程组。普通命令支持独立 stdout/stderr 与退出码。

可信管理程序可通过 [HTTP 与 WebSocket API](docs/api.md) 的 `args` 数组传入命令，使用 `/bin/sh -c` 显式启用 shell 解释。

示例配置使用 `containerd` 后端。创建时 `--image` 选择镜像，省略时使用管理员默认镜像。镜像、解包层和快照由 containerd 管理，状态返回镜像目标 digest。原有配置省略 `runtime_backend` 时使用直接 `runsc` 后端与预备 rootfs。两条路径共享网络与 Executor，具体安装和生命周期约定见 [运行时设计](docs/runtime.md)。

[管理端 Python 示例](examples/agent_tool.py) 展示命令与流式输出。[受限 Agent 示例](examples/sales_agent.py) 使用独立的任务 socket，按模型调用 ID 回填工具结果。

## 四种网络模式

| 模式 | 默认动作 | 适用任务 |
| --- | --- | --- |
| `disabled` | 拒绝全部出站，包括凭证代发 | 离线测试、算法执行、敏感数据处理 |
| `allowlist` | 拒绝，按 allow 规则放行；deny 优先 | 企业 Agent、已知依赖与服务 |
| `public` | 允许公网 HTTP/HTTPS | 通用 Coding Agent、依赖安装、文档查询 |
| `denylist` | 允许公网，按 deny 规则拦截 | 开放开发环境、指定站点封禁 |

```bash
agentbox create --network disabled
agentbox create --network allowlist --allow-domain pypi.org --allow-domain '*.pythonhosted.org'
agentbox create --network public
agentbox create --network denylist --deny-domain example.com --deny-domain '*.example.com'
agentbox network --network disabled SANDBOX_ID
```

示例部署配置采用 `public`。创建请求省略策略时继承管理员配置；空白配置使用空 allowlist。所有模式均经过 nftables 与代理；Public Internet 通过域名访问公网 HTTP 80 / HTTPS 443，涵盖 pip、npm 和 Git HTTPS 使用的网络路径。规则支持 `*.example.com`，匹配各层子域；根域 `example.com` 单独配置。

运行期间可完整替换策略。成功返回前，旧策略的 HTTP 连接池与 CONNECT 隧道会被关闭，进行中的请求可能收到连接中断。包含敏感数据的任务可选择 Disabled 或 Allowlist。完整配置和接口见 [网络策略](docs/network-policy.md)。

## 配置凭证代发

在配置中设置网络策略与固定路由，并在服务环境中提供密钥：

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

## 设计与代码

- [架构与生命周期](docs/architecture.md)：创建事务、清理顺序、流协议、背压、OOM、故障恢复。
- [安全模型](docs/security.md)：信任关系、网络策略语义、资源边界、运维条件。
- [网络策略](docs/network-policy.md)：四种模式、通配符、默认值、在线更新与凭证路由。
- [运行时设计](docs/runtime.md)：containerd、Shim、runsc、Executor 的职责与资源回收。
- [验证报告](docs/validation.md)：真实平台与验收结果、延迟样本解释。
- [简历项目表述](docs/resume.md)：与现有实现及验证对应的项目介绍。

`cmd/agentbox` 提供服务与 CLI；`internal/manager` 协调生命周期；`internal/runtime` 提供 OCI Spec、containerd 和直接 runsc 适配；`internal/network` 管理 CNI 与 nftables；`internal/cgroup` 提供宿主机统计与残留任务补偿回收；`internal/policy` 解释规则；`internal/egress` 执行代理和地址安全检查；`internal/executor` 管理会话与 PTY。

MIT License。
