# Agentbox

基于 gVisor 的单机 AI Agent 安全执行引擎。Go 控制面管理 OCI Bundle、runsc、CNI 网络与 Cgroups v2；沙箱内常驻 Executor 提供流式命令、持久化 PTY 和 WebSocket 重连。适用于 Coding Agent 的代码运行、测试和依赖安装。

```mermaid
flowchart LR
  A[Agent / CLI] -->|HTTP over Unix Socket| D[agentbox daemon]
  D -->|OCI Bundle| R[runsc / Sentry]
  D -->|受保护的 Unix Socket| E[常驻 Executor]
  R --- E
  E --> P[低权限命令 / PTY]
  P --> N[gVisor Netstack]
  N --> C[CNI ptp / Network Namespace]
  C --> F[nftables]
  F --> X[Egress Proxy]
  X --> W[允许的 HTTP / HTTPS 域名]
  X --> B[固定路由凭证代发]
  D --> G[Cgroups v2 / Sentry stats]
```

| 能力 | 实现 |
| --- | --- |
| 隔离执行 | runsc `network=sandbox`；只读根文件系统；每个会话独立 UID；空工作进程 capabilities；`noNewPrivileges` |
| 网络控制 | CNI `ptp` + `host-local`；每沙箱独立 netns/veth；nftables 默认拦截该接口的直连与转发，仅开放指定代理端口 |
| 域名策略 | 精确域名列表；私网、回环、链路本地、元数据地址拦截；DNS 全结果校验；固定解析 IP 建连；HTTPS CONNECT 校验 TLS SNI |
| 凭证隔离 | 宿主机读取环境变量；固定 HTTPS URL、方法和 Header 的代发路由；沙箱通过 `broker.agentbox` 调用 |
| 资源限制 | `memory.max`、禁用 swap、`memory.oom.group`、`cpu.max`、宿主机 `pids.max`；256 MiB 工作区；命令期限与输出配额 |
| 双视角监控 | Cgroup 的内存、CPU throttling、宿主机任务数、OOM；`runsc events --stats` 的 Sentry 内部 CPU、内存和任务数 |
| 交互执行 | WebSocket / NDJSON 输出；PTY resize；重连游标；1 MiB 回放缓冲；32 MiB 单命令输出限额；输入与输出写入期限 |
| 生命周期 | 状态落盘后分配资源；失败回滚；清理失败重试；TTL；OOM 标记；启动时回收遗留沙箱；单目录进程锁 |

## 快速验证

环境：Linux x86_64 / WSL2、Go 1.24+、Docker、curl、make。实验容器拥有独立网络命名空间和 Cgroup 命名空间，`--privileged` 用于容器内部创建 runsc、网络与资源层级。项目的测试网络规则安装在实验容器中。

```bash
make lab              # 校验并准备固定版本的 runsc、CNI、rootfs 和测试镜像
make test check       # 竞态检测、静态检查、格式检查
make integration      # 完整的真实 gVisor 验收
make demo             # 在独立容器中演示 CLI；交互终端中可进入 PTY
```

验收输出位于 `artifacts/integration.json`，包含运行环境、二进制 SHA-256、每项检查和原始延迟样本。可提交的参考结果位于 [验证报告](docs/validation.md)。

实验环境默认 `ptrace`，适配当前 WSL2 的嵌套 seccomp 条件。原生 Linux 示例配置采用 `systrap`，可通过 `AGENTBOX_LAB_PLATFORM=systrap make integration` 验证对应环境。平台由配置显式指定；启动失败会触发资源回收。

## 使用 CLI

按 [部署说明](docs/deployment.md) 启动服务后，管理 API 位于权限 `0600` 的 `/run/agentbox/api.sock`。以下命令以有权访问该 socket 的管理员身份运行：

```bash
agentbox create --memory-mib 512 --cpu-millis 1000 --ttl 1800
agentbox list
agentbox exec SANDBOX_ID -- /usr/local/bin/python3 -c 'print(1 + 1)'
agentbox exec --pty --detach SANDBOX_ID -- /bin/sh
agentbox attach SANDBOX_ID SESSION_ID
agentbox stats SANDBOX_ID
agentbox cancel SANDBOX_ID SESSION_ID
agentbox stop SANDBOX_ID
```

`exec` 默认运行并显示输出，退出时回收该命令会话。`exec --detach` 创建保留会话；`attach` 中按 `Ctrl+]` 断开连接，随后可再次连接并继续使用环境变量和工作目录。PTY 中 `Ctrl+C` 传递给终端前台进程组。普通命令支持独立 stdout/stderr 与退出码。

Agent 可直接调用 [HTTP 与 WebSocket API](docs/api.md)，通过 `args` 数组传入命令；shell 解释由显式的 `/bin/sh -c` 请求启用。

[Python 工具适配示例](examples/agent_tool.py) 展示 Agent 的命令参数如何转换为沙箱请求，并返回 stdout、stderr、退出码和结束原因。

## 配置凭证代发

在配置中加入精确域名与固定路由，并在服务环境中提供密钥：

```json
{
  "allowed_domains": ["api.example.com"],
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

沙箱内通过 HTTP 代理访问 `http://broker.agentbox/model`。代理构造固定上游请求，仅转发 `Content-Type`、`Accept` 与请求正文，并注入宿主机凭证。配置用于可信管理员管理；应为对应上游账号设置独立权限、预算和调用配额。

## 设计与代码

- [架构与生命周期](docs/architecture.md)：创建事务、清理顺序、流协议、背压、OOM、故障恢复。
- [安全模型](docs/security.md)：信任关系、网络策略语义、资源边界、运维条件。
- [验证报告](docs/validation.md)：真实平台与验收结果、延迟样本解释。
- [简历项目表述](docs/resume.md)：与现有实现及验证对应的项目介绍。

`cmd/agentbox` 提供服务与 CLI；`internal/manager` 协调生命周期；`internal/runtime` 生成 OCI Bundle 并调用 runsc；`internal/network` 管理 CNI 与 nftables；`internal/cgroup` 管理资源；`internal/egress` 执行出站策略；`internal/executor` 管理会话与 PTY。

MIT License。
