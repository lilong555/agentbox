# 基于 gVisor 的 AI Agent 安全执行沙箱｜独立开发

面向 Coding Agent 的不可信代码执行场景，使用 Go 构建单机沙箱执行引擎，提供隔离进程、受控出站网络、资源限制与持久化交互终端，并以真实 gVisor 验收验证故障回收和安全策略。

**技术栈：** Go / gVisor / OCI / CNI / Cgroups v2 / Unix Socket / PTY / WebSocket

- **网络隔离与凭证保护：** 基于 gVisor Netstack、Network Namespace 和 CNI 构建独立网络，通过 nftables 强制流量经过 Egress Proxy；实现精确域名白名单、DNS 地址校验与固定 IP 建连、HTTPS SNI 校验，以及宿主机凭证的固定路由代发。
- **进程与资源管理：** 基于 OCI Bundle 对接 runsc，使用持久化状态记录协调创建、回滚和异常回收；结合 Cgroups v2 与 Sentry 统计监控宿主机和沙箱资源，实现 CPU/内存限制、OOM 检测、TTL 清理及服务崩溃恢复。
- **交互式命令执行：** 实现沙箱内常驻 Executor，通过 Unix Socket、PTY 与 WebSocket 提供持久化终端和流式输出；以事件序号与有界回放支持重连，处理取消超时、输出背压、描述符回收和脱离进程组的后代清理。

可演示入口：CLI、HTTP/WebSocket API、独立环境验收脚本。实验平台与数值依据见 [验证报告](validation.md)。
