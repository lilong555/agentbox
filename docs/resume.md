# AgentBox · 面向 Coding Agent 的单机安全执行引擎

用 Go 对接 containerd、runsc Shim 和 gVisor，提供受控网络、资源准入、交互终端与可复验的仓库修复任务。

- **并发与性能**　用分段计时定位快照复制与排队开销，按内存、CPU 和 PID 上限预留资源。在 WSL2、ptrace、缓存镜像下每批同时创建 4 个实例，首条命令完成时间 P95 从 native 单路的 3,014 ms 降至 OverlayFS 单路的 748 ms，再降至四路的 345 ms。每组 120 次。
- **故障回收**　定位 runsc 启动失败后退出通知缺失的问题，按 Task 状态处理 Kill、Wait 与 Delete。单槽基线在第 92 秒仍占用名额。30 次故障注入后均可立即创建替代实例，失败请求含回滚 P95 为 312 ms。
- **网络与执行**　通过 netns、CNI 与 nftables 强制出站流量经过代理，支持四种网络策略、在线撤权、DNS 与 SNI 校验及按沙箱限额的凭证代发。基于常驻 Executor、Unix Socket、WebSocket 与 PTY 提供命令取消、断线回放和终端重连。
- **工具与验收**　实现清单授权的 MCP 编程工具，在独立断网沙箱中运行候选代码。接入 SWE-bench Lite 中 3 个 Flask 任务，在两种测试信息条件下各尝试 9 次。18 份模型编辑记录的补丁摘要与逐项验收结果全部复现。

[代码](../README.md) · [实验环境和样本](validation.md) · [模型结果与失败案例](coding.md)
