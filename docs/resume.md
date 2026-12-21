# 基于 gVisor 的 AI Agent 安全执行与运行时管控｜独立开发

使用 Go 构建单机沙箱执行引擎，为 Agent 提供隔离进程、可撤销的出站访问和持久化终端。通过真实模型生成的销售分析程序验证受限工具调用、数据授权和报告审批。

**技术栈** Go / containerd / gVisor / OCI / CNI / nftables / Cgroups v2 / Unix Socket / PTY / PostgreSQL

- **并发与生命周期** 基于 containerd 和 runsc Shim 管理 Task，按沙箱串行化状态变更，支持创建取消、OOM 回收和失败补偿。在 WSL2、ptrace 与 native 的 30 组并发创建实验中，网络撤权 P95 从 5.98 秒降至 15.62 毫秒，命令取消 P95 从 5.97 秒降至 20.59 毫秒。
- **网络与权限** 通过 Netstack、独立 netns、CNI 和 nftables 强制出站流量经过代理，支持四种网络策略在线切换、DNS 和 SNI 校验、按沙箱授权的凭证代发及额度控制。
- **执行与审计** 通过常驻 Executor、Unix Socket、PTY 和 WebSocket 实现交互终端与断线回放。使用 PostgreSQL 保存工具回执和审批记录，按租户和区域筛选输入，独立复算报告。模拟投递丢响应后按原投递 ID 对账，20 个并发审批请求产生一次投递。

[实验环境与原始数据](validation.md) · [真实模型示例](tasks.md)
