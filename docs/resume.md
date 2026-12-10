# 基于 gVisor 的 AI Agent 安全执行沙箱｜独立开发

面向 Coding Agent 的不可信代码执行场景，使用 Go 构建单机沙箱执行引擎，提供隔离进程、受控出站网络、资源限制与持久化交互终端，并以真实 gVisor 验收验证故障回收和安全策略。

**技术栈：** Go / containerd / gVisor / OCI / CNI / Cgroups v2 / Unix Socket / PTY / WebSocket

- **网络隔离与安全访问：** 基于 gVisor Netstack、Network Namespace 和 CNI 构建独立网络，结合 nftables 与 Egress Proxy 实现强制出站控制；提供按沙箱生效的断网、白名单、公网和黑名单四种策略，支持域名通配符与在线替换，并通过 DNS 地址校验、HTTPS SNI 校验和宿主机凭证代发保护访问链路。
- **运行时与资源治理：** 基于 containerd Go SDK 管理镜像、Snapshotter 与 Container/Task，通过 runsc Shim 接入 gVisor；使用 OCI Spec 传递资源限额，结合 Task 退出事件、Cgroups v2 和 Sentry 统计实现双视角监控、OOM 回收、TTL、失败回滚和守护进程重连。
- **交互式命令执行：** 实现沙箱内常驻 Executor，通过 Unix Socket、PTY 与 WebSocket 提供持久化终端和流式输出；以事件序号与有界回放支持重连，处理取消超时、输出背压、描述符回收和脱离进程组的后代清理。

可演示入口：CLI、HTTP/WebSocket API、独立环境验收脚本。实验平台与数值依据见 [验证报告](validation.md)。
