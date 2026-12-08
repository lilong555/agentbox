# 验证报告

真实 gVisor 集成验收通过 24 项检查，Go 竞态测试与静态检查通过。CLI 演示和 Python Agent 工具适配示例已执行。原始结果保存在 [integration.json](evidence/integration.json) 和 [Go 检查记录](evidence/go-checks.txt)。

## 环境

| 项目 | 实测值 |
| --- | --- |
| 验证时间 | 2026-12-08 16:40，Asia/Shanghai |
| 宿主机 | WSL2，`6.18.58.1-microsoft-standard-WSL2`，x86_64 |
| gVisor | `release-20261130.0`，OCI spec 1.2.1 |
| 平台 | ptrace，专用 Docker 实验容器，Cgroups v2 |
| rootfs | Python 3.13 slim，镜像 digest 固定于准备脚本 |
| 网络 | 实验容器中的受控 HTTP/TLS 端点，完整经过 Netstack、CNI、nftables 和代理 |
| 构建 | `CGO_ENABLED=0 go build -trimpath`；二进制 SHA-256 记录于 JSON |

当前 WSL2 嵌套环境的 systrap 启动遇到 seccomp notify `EBUSY`。本报告的执行与性能数据均来自 ptrace。原生 Linux / systrap 的结果可通过相同脚本单独采集。

## 验收结果

| 检查 | 结果 |
| --- | --- |
| 创建沙箱 | OCI、runsc、CNI、Cgroup、Executor readiness 全链路通过 |
| 隔离执行 | `uname` 返回 gVisor；首条命令 UID 10001；stdout/stderr 与退出码正确 |
| 双视角统计 | 宿主机内存/CPU/任务数和 Sentry 应用数据均有返回 |
| 身份与控制隔离 | 命令 CapEff 为 0；rootfs 写入、控制 socket、Docker socket 访问受限 |
| 网络策略 | 直连公网、元数据、宿主机非代理端口被拦截；允许域名 HTTP/HTTPS 成功；私网 DNS、非法重定向、SNI 不匹配被拦截；凭证代发成功 |
| PTY 重连 | 断线后变量 `VALUE=42`、工作目录 `/tmp` 保留；resize 返回 `37 111` |
| 超时与取消 | 忽略 SIGTERM 的命令在宽限期后终止 |
| 后代回收 | `fork + setsid` 子进程随会话结束回收 |
| 输出限额 | 无限输出命令以 `output_limit` 结束；单位测试确认回放缓冲受限 |
| 高频独立调用 | 30 次调用完成；管理服务 FD 数量 10 → 10 |
| 持久化 shell | 30 次命令往返完成，保留原始延迟样本 |
| 正常清理 | netns、Cgroup、nftables table、工作区挂载、IPAM 租约与 runsc 状态回收 |
| TTL | 1 秒期限触发自动回收 |
| CPU 配额 | 100m 配额下出现实际 CPU throttling 计数 |
| OOM | 128 MiB 预算下触发宿主机 OOM，状态为 `oom_killed` 并完成清理 |
| 管理服务崩溃 | SIGKILL 后重启，遗留沙箱按状态记录回收 |
| 创建失败 | CNI 插件故障注入后进入补偿清理，恢复插件后重试成功 |
| Disabled | 允许域名与其他公网域名的 HTTP/HTTPS 均拒绝，broker 拒绝，离线命令继续运行 |
| Allowlist | 子域及多层子域匹配；根域单列；deny 规则优先；broker 按真实上游域名判断 |
| Public Internet | 默认白名单之外的域名通过 HTTP/HTTPS 访问；私网 DNS、元数据和直连路径拦截 |
| Denylist | 精确域名与子域通配拦截；其他公网域名放行；被封禁上游的 broker 调用拒绝 |
| 包管理器 | Public Internet 下真实 pip 从受控 HTTPS 索引下载 wheel、安装并成功导入 |
| 在线更新 | HTTP 流与 CONNECT 隧道在切换到 Disabled 后关闭；恢复 Denylist 后按新规则访问；从提交更新到会话回收约 267 ms |
| CLI 与策略验证 | CLI 创建 Public 沙箱及在线更新成功；非法策略在分配资源前拒绝；非法更新保留当前策略 |

四种模式同时运行在同一管理服务内，访问矩阵逐一检查策略隔离。每种模式均验证域名、根域、子域、多层子域、新域名、私网地址、元数据地址、HTTP、HTTPS 和 broker。重启恢复检查显式 Denylist 策略随状态保留。

Go 测试额外覆盖规则解析与拒绝优先级、默认配置兼容、混合 DNS 答案、特殊 IP 段、TLS ClientHello 分片及格式错误、broker 路由/认证头控制、每沙箱连接池隔离、在线更新取消待完成 DNS、HTTP 流与 CONNECT 回收、地址复用、并发注册撤销、stdout/stderr、取消、PTY resize、输出限额和重复调用描述符释放。PTY 输入背压测试确认调整终端尺寸后，堵塞写入仍按期限结束。

## 延迟样本

| 路径 | 样本 | 中位耗时 |
| --- | ---: | ---: |
| 沙箱创建 | 1 | 173.77 ms |
| 独立命令：创建会话 → 订阅输出 → 删除会话 | 30 | 9.26 ms |
| `runsc exec /bin/true` | 10 | 7.91 ms |
| 已存在 PTY shell 的命令往返 | 30 | 0.74 ms |

持久化 shell 的 P95 为 1.06 ms。该路径使用 shell 内建 `printf`，在已建立的 WebSocket 上发送命令并等待唯一输出标记。独立命令使用 `/bin/true`，包含 HTTP 请求、进程创建、输出读取和会话回收。`runsc exec` 路径包含宿主机 CLI 启动与新进程执行。

这些路径承担的工作不同，表格用于解释进程和终端复用的成本。当前样本中，独立 Executor 命令的完整生命周期耗时高于直接 `runsc exec`；持久化 shell 展示了复用现有进程的延迟收益。单机样本受 WSL2 调度、ptrace 平台和并行负载影响，适合作为可复现的工程证据。

## 复现

```bash
make lab
make test check
make integration
make demo
```

运行生成 `artifacts/integration.json`、每个沙箱的状态与调试日志。网络测试端点提供固定响应，凭证使用合成测试值；生产网络访问策略按管理员配置的域名和真实 DNS 结果执行。
