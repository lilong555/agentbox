# 验证报告

containerd 后端通过 30 项真实 gVisor 验收，直接 runsc 后端通过 24 项回归验收。Go 竞态测试、静态检查和构建通过，CLI 演示与 Python Agent 工具适配示例已执行。

原始结果分别位于 [containerd 验收](evidence/integration.json)、[runsc 回归](evidence/integration-runsc.json) 和 [Go 检查记录](evidence/go-checks.txt)。两套报告记录同一交付二进制的 SHA-256。

## 环境

| 项目 | 实测值 |
| --- | --- |
| 验证时间 | 2026-12-10 21:36，Asia/Shanghai |
| 宿主机 | WSL2，`6.18.58.1-microsoft-standard-WSL2`，x86_64 |
| containerd | 2.2.1，通过独立 socket 启动专用测试守护进程 |
| gVisor | `release-20261130.0`，官方 `containerd-shim-runsc-v1` |
| 平台 | ptrace，专用 Docker 实验容器，Cgroups v2 |
| snapshotter | native |
| rootfs | Python 3.13 slim，基础镜像 digest 固定于准备脚本 |
| 网络 | 受控 HTTP/TLS 端点与 OCI Registry，沙箱流量经过 Netstack、CNI、nftables 和代理 |
| 构建 | `CGO_ENABLED=0 go build -trimpath`，Go 1.24.3+ |

WSL2 嵌套 systrap 路径遇到 seccomp notify `EBUSY`，Docker 叠加文件系统也无法提供 overlay upperdir。本报告使用 ptrace 与 native；原生 Linux 示例中的 systrap/overlayfs 组合需要在目标机器验收。native 的 snapshot 复制成本计入创建耗时。

## 通用验收

两种后端共享下列 24 项检查，覆盖正常执行、四种网络模式和异常回收。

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
| containerd 重启 | 守护进程离线期间 Executor 持续可达；重启重新连接 Task，Sentry 统计恢复 |
| Task 退出 | 通过 containerd Kill 终止 Task，Wait/状态检查触发 `runtime_exit` 回收 |
| Task 部分创建失败 | runsc 二进制故障后回收 Container、snapshot、lease 及网络资源 |
| 镜像拉取失败 | 缺失镜像返回失败，实例资源与 lease 回收 |

所有终态实例均检查 containerd Container、Task、snapshot 和 lease 已释放。镜像缓存保留，供后续创建复用。根文件系统只读与凭证隔离也在 containerd 路径实际执行。

Go 测试补充验证 OCI Spec 的资源字段、两后端的根目录与隔离设置、配置兼容、网络策略、DNS、TLS、连接撤销、PTY 背压、取消和描述符回收。

## 延迟样本

| 路径 | containerd + native | 直接 runsc |
| --- | ---: | ---: |
| 已有镜像 / rootfs 的沙箱创建 | 5964.61 ms | 156.39 ms |
| 30 次独立 Executor 调用，中位耗时 | 9.88 ms | 9.82 ms |
| 运行时 exec，中位耗时 | `ctr tasks exec` 28.88 ms | `runsc exec` 7.33 ms |
| 30 次已存在 PTY 命令往返，中位耗时 | 1.04 ms | 1.02 ms |
| PTY 命令往返 P95 | 1.63 ms | 1.15 ms |

containerd 路径的 30 次独立调用中，管理服务 FD 数量为 11 → 11；直接 runsc 为 10 → 10。TLS Registry 的首次创建为 6.93 s，关闭 Registry 后缓存创建为 5.86 s。native snapshot 的文件复制占据了创建链路的显著成本。

独立调用包含创建会话、订阅输出与回收；PTY 测量在现有 shell 上发送内建 `printf` 并等待唯一标记；运行时 exec 包含各自 CLI 启动与进程创建。不同路径承担的工作和存储成本不同，样本用于解释当前部署的开销。原始样本和环境信息保存在 JSON 中。

## 复现

```bash
make lab
make test check
make integration
AGENTBOX_LAB_BACKEND=runsc make integration
make demo
```

运行生成 `artifacts/integration-containerd.json` 与 `artifacts/integration-runsc.json`，并保留沙箱状态、运行时和 containerd 日志。网络与 Registry 使用固定响应，凭证为合成测试值，证书只在临时实验环境内信任。
