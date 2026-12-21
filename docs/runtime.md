# 运行时设计

AgentBox 的推荐部署路径采用 containerd Go SDK → runsc Shim → gVisor。containerd 管理镜像、内容存储、rootfs snapshot 与 Container/Task。AgentBox 管理 Agent 任务的生命周期、安全网络、凭证、交互执行和资源治理。

| 组件 | 职责 |
| --- | --- |
| AgentBox Manager | 创建状态、TTL、资源请求、网络协调、故障补偿、策略切换 |
| containerd | Image Pull、Content Store、Snapshotter、Container 元数据、Task 服务 |
| `containerd-shim-runsc-v1` | 宿主机侧运行时适配、进程监督、Task IO/Wait/Exit、守护进程重连 |
| runsc / Sentry | OCI 隔离、系统调用处理、Netstack、Cgroup 资源限制 |
| Executor | 沙箱内部的命令、PTY、会话状态、流式输出和取消语义 |
| CNI / nftables / Egress Proxy | 独立网络、强制经过代理、四种访问策略和凭证代发 |

## 镜像和文件系统

创建请求通过 `image` 指定 OCI 镜像引用，省略时使用管理员的 `image` 配置。首次使用由 SDK 拉取和解包，后续创建复用同一命名空间内已存在的镜像和解包层。固定 digest 的引用适合可重复部署。已缓存标签按现有解析结果复用，更新标签由管理员管理。

每个沙箱分配独立的可写 snapshot，使运行时能够为标准镜像创建挂载点。OCI 的 `Root.Readonly=true` 在应用启动前封闭根文件系统写入。`/work`、`/tmp` 等挂载提供有容量上限的写入空间。默认 `overlayfs` 通过共享只读层和独立写层准备根文件系统，`native` 在创建时复制文件。两种 snapshotter 的对照见[验证报告](validation.md)。

镜像中的默认命令和环境由 Executor 的显式配置覆盖。SDK 仅使用镜像文件系统，Executor 静态二进制通过只读挂载进入沙箱。镜像拉取由宿主机控制面执行，镜像仓库连通性与认证由管理员管理。沙箱网络策略应用于 Agent 执行流量。

## Shim 与启动计时

每个 containerd Task 都独占一个 gVisor 沙箱。OCI 注解 `io.kubernetes.cri.container-type=sandbox` 让官方 Shim 按初始沙箱进程处理标准流，使用 Task 的 `cio.NullIO`。Executor 会话数据通过独立的 Unix Socket 传输。指定的 gVisor 版本会在缺省标准流的创建路径中捕获命令输出，子进程持有输出管道时可能等待 5 秒才关闭。相关实现见 [Shim 进程类型](https://github.com/google/gvisor/blob/release-20261130.0/pkg/shim/v1/runsc/service.go#L858)、[初始进程 IO](https://github.com/google/gvisor/blob/release-20261130.0/pkg/shim/v1/proc/init.go#L169) 和 [runsc 命令等待期限](https://github.com/google/gvisor/blob/release-20261130.0/pkg/shim/v1/runsccmd/runsc.go#L760)。

沙箱状态中的 `startup` 记录排队、网络配置、镜像准备、Container 与 snapshot 创建、Task 创建与启动、Executor 就绪检查的毫秒耗时，字段分别是 `queue_ms`、`network_ms`、`image_ms`、`snapshot_ms`、`task_ms` 和 `ready_ms`。就绪探测在首次连接失败后从 2 ms 退避到 50 ms。直接 runsc 的 `task_ms` 记录启动命令耗时。工作区、日志写入与客户端通信也需要时间，端到端延迟以客户端时钟为准。

## 创建与回收

创建时先记录 AgentBox 的资源所有权，再准备 CNI、防火墙、限额工作区和代理策略，最后调用 containerd。

```text
Journal → CNI / nftables → Workspace / Policy
  → Lease → Image / Unpack → Snapshot → Container → Task.Create → Task.Start
  → Executor readiness → Task.Wait → running
```

AgentBox 提供 OCI Spec 中的进程、挂载、隔离和资源要求。containerd 为 Task 生成 Bundle、挂载 rootfs 并启动官方 Shim。`io.containerd.runsc.v1` 的每沙箱配置固定平台和网络模式。Cgroup 叶子目录及 CPU、内存、swap、PID 限额由 runsc 应用，AgentBox 准备可委派的父级并读取宿主机统计。

沙箱 ID 同时用作 Container、snapshot 和 lease 的键，所有权标签指向管理状态目录。Lease 保护创建过程和运行期间的资源。Container 元数据落盘前发生故障时，也可按 ID 回收已分配 snapshot。停止时先撤销出站、采集最后的 OOM 统计，再执行 Task kill/wait/delete、Container/snapshot 删除、lease 删除，最后回收网络和工作区。宿主机 Cgroup 残留任务由补偿逻辑杀死并清理。回收失败保存 `cleanup_failed` 并持续重试。

容器和 snapshot 的所有权在回收前校验。镜像缓存由 containerd 持有，正常沙箱清理会释放实例资源，镜像仍供后续创建复用。管理员可使用 containerd 的镜像与 GC 工具管理缓存容量。

## 退出与恢复

在 [runsc Shim](https://github.com/google/gvisor/blob/release-20261130.0/pkg/shim/v1/proc/init.go#L424-L455) 中，启动成功后才启动等待退出的协程。根任务的 [Start 失败分支](https://github.com/google/gvisor/blob/release-20261130.0/pkg/shim/v1/proc/init_state.go#L85-L106) 可能保留 Created 状态与非零 PID。若此时进入 [WithProcessKill](https://github.com/containerd/containerd/blob/v2.2.1/client/task_opts.go#L144-L181)，等待的退出通知可能一直缺席。

[删除逻辑](../internal/runtime/containerd.go) 对 Stopped 直接请求删除，对已有 PID 的 Created 发送全进程 SIGKILL，对已运行的任务保留 Kill 与 Wait。随后交给 [Task.Delete](https://github.com/containerd/containerd/blob/v2.2.1/client/task.go#L361-L421) 再次校验状态。删除失败的实例继续保留预留量和清理记录，供后台重试。单槽故障实验使用错误格式的可执行文件，随后以正确文件尝试立即创建新实例。

Task.Wait 通知进程退出，管理循环结合 Cgroup OOM 数据确定结束原因并清理。containerd 暂时断开时重新建立 Wait，并通过状态轮询补充检测。守护进程离线期间，Shim、Sentry 和 Executor 继续运行，已有 Unix Socket 数据面仍可执行命令。containerd 重启后重新连接 Task。

AgentBox 自身重启采用回收遗留沙箱的既有语义。磁盘状态保留后端、镜像引用、解析 digest 和网络策略，启动恢复按记录清理资源。变更后端前应使用原配置停止活动实例。同一状态目录的 containerd 地址、命名空间、snapshotter 和 Cgroup 根目录应保持稳定。

## 两种后端

以下片段采用 containerd 后端。

```json
{
  "runtime_backend": "containerd",
  "containerd_address": "/run/containerd/containerd.sock",
  "containerd_namespace": "agentbox",
  "snapshotter": "overlayfs",
  "image": "docker.io/library/python:3.13-slim"
}
```

已有 rootfs 或需要底层调试时，可选择直接 runsc 后端。

```json
{
  "runtime_backend": "runsc",
  "rootfs": "/var/lib/agentbox/rootfs"
}
```

旧配置省略 `runtime_backend` 时使用 runsc。直接路径由 AgentBox 写出 Bundle，镜像请求使用 containerd 后端处理。两条路径共享 OCI 安全配置、CNI、四种网络策略、Executor、Cgroup 统计和生命周期检查。

## 资源统计

`host` 来自真实 Cgroups v2，包含运行时和应用的宿主机成本。containerd 路径通过 Task Metrics 读取 Shim 从 Sentry 转换的统计，`sentry.source=runsc-shim`，`metric_type` 标识格式。直接路径保留 `runsc events --stats` 数据。`sentry.data` 按实际运行时格式返回，protobuf 64 位整数以 JSON 字符串表示。调用方应按来源和类型解释单位。

推荐版本为 containerd 2.2.1 与 gVisor `release-20261130.0`。这套 Shim 采用新版启动协议，实验已对版本组合做实际验收。containerd snapshotter 保存文件系统层。运行中的内存、进程与终端状态持续由 Sentry 和 Executor 持有。
