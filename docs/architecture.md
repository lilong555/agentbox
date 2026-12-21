# 架构与生命周期

AgentBox 面向单机、单管理员控制的 Agent 执行环境。推荐运行路径采用 containerd、runsc Shim 和 gVisor，每个沙箱拥有独立 Task、rootfs snapshot、Sentry、Gofer、网络命名空间、Cgroup、256 MiB 工作区和常驻 Executor。管理调用通过宿主机 Unix Socket，执行调用再经过挂载到沙箱的专用 Unix Socket。

## 资源创建与恢复

```mermaid
stateDiagram-v2
  [*] --> creating: 生成随机 ID 并 fsync 状态
  creating --> running: Cgroup / CNI / 防火墙 / OCI / readiness
  creating --> stopping: 创建失败
  running --> stopping: stop / TTL / OOM / runtime exit
  stopping --> stopped: 回收成功
  stopping --> oom_killed: 检测到 memory.events OOM
  stopping --> cleanup_failed: 回收失败
  cleanup_failed --> stopping: 监控循环重试
  running --> stopping: 管理服务重启
```

创建先将随机 ID 与所有权记录原子落盘，再通过 CNI 创建点对点 veth 和地址、安装 nftables 规则，随后准备工作区和网络策略。containerd 管理镜像、snapshot、Container 和 Task，Shim 调用 runsc 并应用 OCI 资源限制。只有 Executor 健康检查通过后，沙箱进入 `running`。

ID 同时决定 netns 名称、nftables table、Cgroup 路径与 Bundle 目录。创建中途崩溃时，服务可用该 ID 重试回收。状态文件采用临时文件、文件 fsync、rename、目录 fsync。每个状态目录通过 flock 限制一个管理实例。

清理先撤销代理入口，采集最后的 Cgroup/OOM 数据，再通过后端删除运行实例。containerd 路径按 Task、Container、snapshot、lease 的顺序回收。宿主机残留任务由 Cgroup 补偿清理，随后释放 CNI/netns 与工作区。防火墙保留到网络设备回收完成。失败记录进入 `cleanup_failed`，监控循环持续重试。终态记录上限为 256，创建新沙箱时清理最早的终态目录。

服务重启将遗留运行实例回收，并记录 `stop_reason=recovered`。工作区采用有大小限制的 tmpfs，生命周期跟随沙箱。Agent 应在终止前读取需要保存的产物。Executor 自带沙箱总存活期限，管理服务中断期间仍会在到期后停止命令。

## 网络机制与策略

`internal/network` 建立 netns、CNI veth 和 nftables 规则，强制出站流量进入代理。`internal/policy` 定义 Disabled、Allowlist、Public Internet 和 Denylist，以及默认动作和域名规则。`internal/egress` 根据沙箱源地址选取策略，执行 HTTP/CONNECT 协议、DNS、公网地址和 SNI 检查。策略解释与底层强制控制分别维护。

每个沙箱的策略绑定拥有独立上下文、HTTP 连接池及活动连接集合。每次 HTTP 请求按当前绑定判定，HTTPS 在建立隧道时判定。broker 使用真实上游域名判定。连接池在沙箱之间隔离，避免已建立连接影响其他沙箱的策略。

创建先持久化实际策略，再将它注册到代理。在线更新经过验证、状态落盘、绑定替换、旧绑定回收，操作与停止串行化。撤销时取消待完成 DNS 和 HTTP 请求，关闭上游连接及 CONNECT 两端，释放连接池。写入失败触发出站撤销和实例回收。IPAM 后续复用地址时注册新的策略绑定。

## OCI 与进程身份

Bundle 使用只读 rootfs，挂载 `/proc`、`/dev/pts`、有容量上限的 `/tmp`、`/dev/shm`、独立 `/run` 和 `/work`。Sentry 使用 `--network=sandbox --directfs=false --host-uds=create`。允许创建宿主机 Unix Socket 的路径仅来自显式挂载，控制目录属 root，权限为 `0700`，socket 为 `0600`。

Executor 以沙箱内 root 运行，保留 `SETUID`、`SETGID`、`KILL` 三项能力，用于启动低权限任务与回收进程。每条命令使用单调分配的独立 UID，命令进程实际 capabilities 为空。共享 GID 65532 支持同一沙箱内工作文件流转。UID 在沙箱生命周期内保持唯一。

普通命令建立独立进程组，PTY 命令建立独立 session 和 controlling terminal。取消先发 SIGTERM，300 ms 后发 SIGKILL。结束后按会话 UID 扫描 `/proc`，杀死并回收脱离进程组的后代。该路径覆盖 shell 后台任务、`setsid` 与双重 fork。会话总量与运行时长均有上限，沙箱停止提供最终回收保证。

## 流式执行与背压

一个命令会话有单调事件序号。输出保存到最多 1 MiB 的回放环形窗口，事件包含 stdout、stderr、PTY 输出与退出码。订阅端通过 `after=N` 重连。超出回放窗口时收到 `gap` 事件。退出事件保留到会话删除。

执行过程持续读取子进程输出。慢客户端只影响自己的订阅，写操作有期限。终端断线后会话继续运行。累计输出达到 32 MiB 时取消命令，防止无限输出消耗资源。输入单帧上限 32 KiB，WebSocket / JSON 总帧上限 64 KiB。PTY master 使用可轮询描述符，使超时和关闭能够打断 IO。

每沙箱最多 16 个运行会话、128 个保留会话。CLI 普通 `exec` 自动删除已完成会话，`--detach` 由调用方显式管理。常驻 Executor 复用 Unix Socket/HTTP 连接。持久化 shell 进一步复用进程与终端状态。

## 双视角资源数据

宿主机 Cgroups v2 反映 Sentry、Gofer、平台线程及实际宿主机内存成本。Sentry 统计反映沙箱视图下的 CPU、应用内存与任务数量。containerd 通过 Task Metrics 和 Shim 读取，直接 runsc 路径使用 `events --stats`。两组数据分别显示在 `/stats` 的 `host` 和 `sentry` 字段，保留各自单位与含义。

OCI Spec 传递 CPU、内存、swap 和 PID 预算，runsc 负责创建叶子 Cgroup 与应用限制。`cpu.max` 控制 CPU，`memory.max` 限制内存，`memory.swap.max=0` 禁用交换，`memory.oom.group=1` 将 OOM 处理为整个 Cgroup 的终止事件。`pids.max` 约束宿主机任务，命令 `RLIMIT_NPROC` 取请求的 PID 配额。宿主机 PID 数与 Sentry 任务数分别监控。

监控循环每 500 ms 读取资源与运行状态，结合 Task.Wait 退出通知清理实例，捕获 OOM 后保留计数。containerd 暂时离线时重试状态和 Wait，Executor 数据面持续可用。每个沙箱最多有一个在途巡检。运行时状态查询和清理重试各限 4 路并发，查询返回时复核实例状态。

## 并发与资源准入

管理器的全局锁保护索引、已发布的状态副本和准入记录。请求先在锁内检查总数及内存、CPU 和 PID 预算，预留成功后再排队。默认最多 8 个实例。排队请求可通过上下文取消，实例 TTL 从取得创建名额后开始。发布 `creating` 状态与移除临时预留在同一个临界区完成。创建中、运行中、停止中和清理失败的实例都继续占额，终态落盘后才释放。历史目录的清理单独串行执行，磁盘操作期间其他实例仍能查询状态。

`create_concurrency` 控制同时启动的实例数，省略配置时为 1，示例配置为 4。每个镜像引用有独立的准备锁，等待者取消时保留其他请求的租约。持锁请求检查本地缓存，必要时拉取并解包。并发拉取中相同层的工作再由 containerd 的解包锁协调。创建 Container、Task 和等待 Executor 就绪可以并行执行。慢速镜像仍会占用一个工作名额。

每个沙箱的生命周期锁负责创建、修改权限、停止与回收。停止请求会先取消该实例的创建上下文。创建者在就绪和落盘后检查期限、取消和关服状态，再发布运行态。其他沙箱的查询和会话转发可以从已发布状态取得信息。策略替换和清理重试会核对代理绑定的归属，确保 IP 复用后旧任务的清理只影响原实例。

关服关闭准入，取消排队与进行中的创建，等待监控任务及已准入操作退出，最后回收实例并关闭运行时客户端与目录锁。

## 编程任务

一个 MCP 进程持有一份已校验的仓库快照。查找、读取、版本检查和替换都在已授权的内存文件中完成。每次运行从当前快照创建独立断网沙箱，通过 Executor 在第一条会话前上传文件，命令结束后销毁实例。命令内产生的临时修改随实例清理。审核程序只读取明确提交的文件编辑，并可在全新环境复验。详见[工具协议与 Flask 任务](coding.md)。
