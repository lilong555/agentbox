# HTTP 与 WebSocket API

管理 API 运行在 Unix Socket 上，默认 `/run/agentbox/api.sock`，权限 `0600`。工作区初始化请求上限 6 MiB，其他 JSON 请求体上限 64 KiB。路径中的 ID 由创建接口返回。

| 方法 | 路径 | 含义 |
| --- | --- | --- |
| GET | `/health` | 服务健康状态 |
| POST | `/v1/sandboxes` | 创建沙箱 |
| GET | `/v1/sandboxes` | 列出保留的沙箱状态 |
| GET | `/v1/sandboxes/{id}` | 查询状态 |
| DELETE | `/v1/sandboxes/{id}` | 停止并回收资源，终态重复调用返回 204 |
| GET | `/v1/sandboxes/{id}/stats` | 宿主机与 Sentry 资源数据 |
| PUT | `/v1/sandboxes/{id}/network-policy` | 完整替换运行沙箱的网络策略并回收旧策略连接 |
| DELETE | `/v1/sandboxes/{id}/credential-routes` | 撤销该实例全部凭证代发权限，返回更新后的沙箱状态 |
| POST | `/v1/sandboxes/{id}/workspace` | 在首条命令前一次性上传普通文件 |
| POST | `/v1/sandboxes/{id}/sessions` | 启动命令或 PTY 会话 |
| GET | `/v1/sandboxes/{id}/sessions/{sid}` | 查询命令状态 |
| DELETE | `/v1/sandboxes/{id}/sessions/{sid}` | 取消并删除会话 |
| POST | `/v1/sandboxes/{id}/sessions/{sid}/input` | stdin、EOF、resize、signal |
| GET | `/v1/sandboxes/{id}/sessions/{sid}/events?after=N` | NDJSON 输出流 |
| GET | `/v1/sandboxes/{id}/sessions/{sid}/ws?after=N` | WebSocket 双向流 |
| GET | `/metrics` | Prometheus 创建、资源预留、拒绝、代理及沙箱状态指标 |

此 socket 面向可信管理员。模型工具接入使用[编程任务 MCP 服务](coding.md)或[报表任务 API](tasks.md)。创建时可设置 [credential_routes](network-policy.md#凭证与敏感任务)。无效路由返回 400，容量耗尽返回 429，服务关闭期间返回 503。查询结果中的 [startup](runtime.md#shim-与启动计时) 包含分阶段计时。

## 一次性工作区

在创建沙箱后、创建任何会话前，通过 `POST /v1/sandboxes/{id}/workspace` 将文件内容写入该实例的 `/work`。数据字段使用标准 Base64。下面的文件内容为 `hello` 加换行。

```json
{"files":[{"path":"src/input.txt","data":"aGVsbG8K"}]}
```

每次上传 1 至 512 个文件，每个最多 512 KiB，解码后合计最多 4 MiB。相对路径规则见[协议定义](../internal/protocol/workspace.go)。重复路径、文件与目录冲突、越界路径及非法请求返回 400。成功返回 204，重复上传或已尝试启动会话后上传返回 409。写入中途失败时 Executor 拒绝后续会话，调用方应删除实例并重新创建。上传内容只包含文件名和数据，宿主机目录由调用方自行授权。

普通会话可设置 `"close_stdin":true`，进程启动后立即向输入流发送 EOF，适用于批处理和测试运行。PTY 需要保留输入流。MCP 服务会回收该次试跑使用的沙箱。

## 创建与资源指标

创建超过总预算时返回 429，错误信息带有 `max_sandboxes`、`memory_bytes`、`cpu_millis` 或 `pids`。执行服务以配置的资源上限计算预留量。已准入请求在排队时就占用名额。

| 指标 | 含义 |
|---|---|
| `agentbox_create_pending` | 已准入、尚未发布为 creating 的请求，包含排队与准备工作 |
| `agentbox_create_inflight`、`agentbox_create_concurrency` | 当前占用的启动工作名额和配置上限，部分请求同时处在 pending |
| `agentbox_reserved_sandboxes`、`agentbox_max_sandboxes` | 已占用的实例名额及总上限 |
| `agentbox_reserved_memory_bytes`、`agentbox_reserved_cpu_millis`、`agentbox_reserved_pids` | 预留内存、CPU 毫核和 PID 配额 |
| `agentbox_max_reserved_{memory_bytes,cpu_millis,pids}` | 各维度总预算，0 表示该维度仅受单实例限制和实例数量约束 |
| `agentbox_admission_rejected_total` | 当前 daemon 进程累计因容量不足拒绝的创建次数 |

## 创建与执行

```bash
curl --unix-socket /run/agentbox/api.sock \
  -H 'Content-Type: application/json' \
  -d '{"image":"docker.io/library/python:3.13-slim","limits":{"memory_bytes":536870912,"cpu_millis":1000,"pids":256},"ttl_seconds":1800,"network_policy":{"mode":"public"}}' \
  http://agentbox/v1/sandboxes

curl --unix-socket /run/agentbox/api.sock \
  -H 'Content-Type: application/json' \
  -d '{"args":["/usr/local/bin/python3","-c","print(42)"],"dir":"/work","timeout_ms":30000}' \
  http://agentbox/v1/sandboxes/SANDBOX_ID/sessions
```

`limits` 中的零值使用管理员默认值，非零值须处于配置允许范围。`timeout_ms` 默认为 300000，最大 3600000。沙箱 TTL 由创建请求和管理员最大值约束。

containerd 后端支持 `image`，省略时继承管理员默认镜像，短名称会规范化为完整引用。创建结果包含 `runtime_backend`、`image` 和解析后的 `image_digest`。创建事务期限为 5 分钟，CLI 对创建请求使用相同期限。镜像首次拉取与解包会延长创建时间。直接 runsc 后端使用预备 rootfs。宿主机控制面负责镜像拉取，沙箱的网络策略用于 Agent 代码流量。

`network_policy` 省略时继承管理员配置，显式对象须包含 `mode`：`disabled`、`allowlist`、`public` 或 `denylist`。创建和查询返回实际策略。规则结构、默认动作与在线更新示例见 [网络策略](network-policy.md)。无效策略返回 400。更新已结束的沙箱返回 409。未知 ID 返回 404。

PTY 请求增加 `"pty":true,"rows":24,"cols":80`。会话创建返回 `id`、`pid`、`created_at` 和 `last_seq`。PTY shell 的环境变量和工作目录在同一 session 内持续存在。

## 流协议

所有数据使用 JSON。`data` 为 Base64 编码的字节串，以保持二进制输出完整。

```json
{"seq":1,"type":"started"}
{"seq":2,"type":"output","stream":"stdout","data":"NDIK"}
{"seq":3,"type":"exit","code":0,"reason":"exited"}
```

`reason` 可能为 `exited`、`cancelled`、`timeout`、`output_limit`、`shutdown`。重连游标早于 1 MiB 回放窗口时，返回 `{"type":"gap","seq":N,"reason":"replay buffer exceeded"}`，随后从最早保留事件开始输出。沙箱整体被 OOM 终止时，控制连接可能提前断开，调用方应查询沙箱状态及 OOM 计数。

客户端可以发送以下四类输入消息。

```json
{"type":"stdin","data":"ZWNobyBoZWxsbwo="}
{"type":"resize","rows":40,"cols":120}
{"type":"signal","signal":"INT"}
{"type":"eof"}
```

支持 `INT`、`TERM`、`KILL`。PTY 中的终端字符由 PTY 驱动交给前台进程组。WebSocket 无 Origin 的本地管理客户端可直接连接。浏览器集成应通过明确授权的控制面。

## 资源数据

`host.memory_current_bytes` / `memory_peak_bytes` 单位为字节。`cpu_usage_usec` / `cpu_throttled_usec` 单位为微秒。`pids_current` 是宿主机任务数。containerd 的 `sentry.source=runsc-shim`，`metric_type` 标识格式，`data` 为 Shim 转换的 Sentry 指标，protobuf 的 64 位整数使用 JSON 字符串。直接路径保留 `runsc events --stats` 的 JSON。CPU 单位依据格式解释，v1 `cpu.usage.total` 为纳秒，v2 `cpu.usage_usec` 为微秒。内存为字节。PID 字段反映沙箱内部任务。

终态实例返回最后采样的宿主机数据。`sentry_error` 表示该次 Sentry 读取失败，调用方可结合沙箱生命周期判断。`oom_kills` 与 `stop_reason` 位于沙箱状态中。
