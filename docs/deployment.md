# 部署与演示

## 实验环境

准备 Linux x86_64 或 WSL2、Cgroups v2、Go 1.25+、Docker、Git、make、curl 和 Python 3.10+。先确认运行账户有 Docker 权限。编程示例可使用 uv 或 Python venv 与 pip。报表示例还需要 PostgreSQL 服务端命令。

```bash
make evidence
make lab
make coding
make integration
AGENTBOX_LAB_SNAPSHOTTER=overlayfs make integration
AGENTBOX_LAB_PLATFORM=kvm AGENTBOX_LAB_SNAPSHOTTER=overlayfs make integration
AGENTBOX_LAB_BACKEND=runsc make integration
```

`prepare-lab.sh` 固定 containerd 2.2.1、gVisor `release-20261130.0` 和 CNI `v1.6.2`。gVisor 发行包经过 SHA-512 校验，包含 runsc、官方 Shim 与 `gvisor-bin/`，安装时保持相对路径。实验从固定 digest 的 Python 镜像构造 OCI 测试镜像，使用独立 containerd 实例和 native snapshotter。

验收容器使用独立网络命名空间、私有 Cgroup 命名空间和专用 containerd socket，复用宿主机已有 Docker 服务启动测试容器。实验中的 rootfs CA、DNS 映射和模拟凭证写入临时容器，OCI registry fixture 用于验证 TLS 镜像拉取和缓存。输出证据保存在项目 `artifacts/`。镜像与下载缓存在本地供下次复用。

实验默认 ptrace。有可用 `/dev/kvm` 的主机还可以选择 kvm。当前 WSL2 上已对这两种平台进行独立验收。嵌套 systrap 路径在安装 seccomp notify 规则时出现 `EBUSY`，外层错误显示 `out of memory`，Cgroup 的 `oom_kill` 计数为零。需要区分运行时初始化失败与真实内存超限，可同时查看 `artifacts/lab.*/` 中的 runsc 日志和宿主机 `memory.events`。部署时按目标内核显式选择平台。

实验为 containerd 的数据目录分配临时 Docker 卷，避免将 OverlayFS 的 upperdir 叠在容器的可写层上。卷的底层文件系统需要支持所选 snapshotter。通用回归默认使用 native，编程示例和启动对照支持 OverlayFS。可设置 `AGENTBOX_LAB_CREATORS` 调整实验并行度，默认值为 4。

## 原生 Linux 部署

准备 Go 1.25+、containerd 2.2.1、Cgroups v2、`iproute2`、`nftables`、CNI 插件和完整 gVisor 发行目录。确保 containerd 服务可用，以 root 安装。

```bash
make build
install -m 755 bin/agentbox /usr/local/bin/agentbox
install -m 755 bin/agentbox-mcp /usr/local/bin/agentbox-mcp
install -d -m 700 /etc/agentbox /var/lib/agentbox /run/agentbox
install -d -m 755 /opt/gvisor /opt/cni/bin
tar --zstd -xf .cache/gvisor.tar.zstd -C /opt/gvisor
install -m 755 bin/ptp bin/host-local /opt/cni/bin/
ln -sf /opt/gvisor/containerd-shim-runsc-v1 /usr/local/bin/containerd-shim-runsc-v1
install -m 600 deploy/config.example.json /etc/agentbox/config.json
agentbox doctor --config /etc/agentbox/config.json
agentbox serve --config /etc/agentbox/config.json
```

containerd 守护进程的 PATH 需要包含 Shim 所在目录。直接 Go SDK 路径通过 `WithRuntime` 设置 Shim，无需借助 CRI 的 RuntimeClass 配置。镜像、containerd Unix Socket、namespace 和 snapshotter 通过配置指定，默认创建 Python 镜像沙箱。首次拉取需要宿主机访问镜像仓库，使用固定 digest 可确保文件系统版本。完整职责与生命周期见 [运行时设计](runtime.md)。

直接 runsc 后端使用 `runtime_backend=runsc`，并将准备好的 rootfs 解包到配置路径。镜像选择使用 containerd 路径。切换前先使用原配置停止活动沙箱。

选择独立网段并设置默认 `network_policy`。示例配置采用 `public`，适合通用 Coding Agent。敏感任务可选择 `disabled` 或 `allowlist`，四种模式的配置见 [网络策略](network-policy.md)。默认网段为 `10.83.0.0/16`，代理端口为 18080。防火墙按沙箱 veth 绑定规则。已有宿主机安全策略也会参与最终判断，应允许该接口到对应代理端口的流量。

配置中的 `cgroup_root` 必须位于可委派的 Cgroups v2 层级，父级需允许启用 cpu、memory、pids 控制器。常规 systemd 主机可使用默认 `/sys/fs/cgroup/agentbox`。嵌套容器先将容器自身任务移到单独子组，再启用父级控制器，实验脚本包含该步骤。

### 容量规划

`limits` 给出单实例上限和默认请求量。`max_reserved` 按请求的内存、CPU 和 PID 上限累计准入。每个维度省略或填 0 表示关闭该维度的总量校验。以下片段可合并到服务配置。

```json
{
  "max_sandboxes": 8,
  "create_concurrency": 4,
  "limits": {"memory_bytes": 536870912, "cpu_millis": 1000, "pids": 256},
  "max_reserved": {"memory_bytes": 2147483648, "cpu_millis": 4000, "pids": 1024}
}
```

按默认资源申请时，以上配置最多接纳 4 个实例。若每个实例都请求 256 MiB、500m CPU 和 128 个 PID，可接纳 8 个实例，同时启动的最多 4 个。排队、停止和清理重试都保留资源，容量耗尽立即返回 HTTP 429。通过 [`/metrics`](api.md#创建与资源指标) 观察预留量和拒绝计数，通过沙箱 `/stats` 观察实际占用。为宿主机服务、页缓存、镜像和工作区另留余量。

## systemd

```bash
install -m 644 deploy/agentbox.service /etc/systemd/system/agentbox.service
systemctl daemon-reload
systemctl enable --now agentbox
journalctl -u agentbox -f
```

凭证写入 root 所有、权限 `0600` 的 `/etc/agentbox/secrets.env`，以 `NAME=value` 提供给服务。配置文件引用环境变量名称。`systemctl restart agentbox` 会触发运行沙箱清理，业务控制面可据此重建执行环境。

## 面试演示顺序

创建沙箱后运行 `id` 与 `uname -a`，展示低权限身份和 gVisor 内核视图。创建一个 detached shell，设置环境变量并切换目录，断开后再次连接。运行持续输出或超时命令，展示限额和取消。再查询 `/stats` 对照宿主机与 Sentry 数据。最后运行 `make integration`，查看网络拦截、凭证隔离、OOM 和服务崩溃恢复的机器可读证据。

## 清理

先停止服务，确认所有运行沙箱已经回收，再删除数据目录或测试镜像。`make integration` 的容器自动退出并删除。工作区数据随沙箱终止释放。需要长期保存的任务产物应在停止前通过执行 API 导出。
