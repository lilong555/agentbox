# 受限 Agent 工具与报告审批

销售分析示例把模型的动作限制在读取字段说明、执行季度分析和提交复核三个工具中。模型通过任务 socket 提出调用，Go 服务 `task-runner` 持有 AgentBox 管理 socket。主管审批和投递由可信管理程序发起。

## 运行实验

WSL2 或 Linux 上使用普通用户运行，需 Docker、Go、Python 3、PostgreSQL 服务端工具和 `pg_config`。脚本为每次实验创建临时 PostgreSQL 集群和独立 Docker 容器。数据库只监听私有目录内的 Unix Socket。测试数据、证书和模拟收件箱随实验结束回收。

```bash
make lab
make tasks
AGENTBOX_LAB_BACKEND=containerd make tasks
```

`make tasks` 默认使用直接 runsc，覆盖 12 组金额口径、12 组授权与参数拒绝、程序输出校验、审批冲突和投递对账。要让模型生成分析程序，先为运行 Harness 的进程设置支持 Responses API 的 `AGENTBOX_MODEL_URL`（含 `/v1`）、`AGENTBOX_MODEL` 和 `AGENTBOX_MODEL_KEY`。

```bash
AGENTBOX_LAB_BACKEND=containerd bash scripts/task-lab.sh --model
bash scripts/task-lab.sh --eval
```

`--model` 运行一次真实工具循环和审批投递实验。`--eval` 运行五个任务、两种错误反馈、各三轮。模型密钥由宿主机示例进程读取。发送给模型的内容包括任务指令、工具定义、参数历史、数据字段说明、获准汇总值和经过筛选的错误提示。

## 一次工具调用

```mermaid
sequenceDiagram
    participant H as Agent Harness
    participant R as task-runner
    participant D as PostgreSQL
    participant M as AgentBox
    participant E as gVisor Executor
    H->>R: 工具名、参数、调用 ID 和任务凭据
    R->>D: 校验身份、授权、幂等键，登记尝试
    D-->>R: 已提交回执或新尝试号
    R->>M: 创建独占断网沙箱
    M->>E: 创建非 PTY Python 会话
    R->>D: 绑定沙箱和会话，复核授权
    R->>M: 分帧输入选定数据并发送 EOF
    M->>E: stdin
    E-->>R: 经 Manager 转发 NDJSON
    R->>R: 独立复算并验证结果
    R->>M: 删除会话，回收沙箱
    R->>D: 核对权限和尝试号，提交报告及回执
    R-->>H: 返回获准指标和原工具调用 ID
```

接口为 `POST /v1/tasks/{task_id}/tools`，通过 `Authorization: Bearer <token>` 传入短期票据。服务端从 Unix Socket 的 `SO_PEERCRED` 取得实际 UID，核对任务主体。请求上限 32 KiB，工具参数严格解码，单任务最多登记 32 个操作。下例为分析请求。

```json
{
  "tool_call_id": "call_02",
  "turn": 2,
  "index": 0,
  "tool": "analyze_sales",
  "arguments": {
    "dataset_ref": "east_sales",
    "quarters": ["Q2", "Q3"],
    "code": "import csv, sys, json\nr=list(csv.DictReader(sys.stdin))\ndef total(q): return sum(int(x['amount_fen']) for x in r if x['quarter']==q)\nprint(json.dumps(dict(rows=len(r),q2_fen=total('Q2'),q3_fen=total('Q3'))))"
  }
}
```

| 工具 | 输入 | 成功结果 |
| --- | --- | --- |
| `describe_dataset` | 空对象 | 资源引用、数据版本、列名和季度 |
| `analyze_sales` | 资源引用、季度、至多 12 KiB 的 Python 程序 | `rows`、`q2_fen`、`q3_fen`、`growth_bps` |
| `submit_for_review` | 空对象 | `pending` 与冻结报告的 SHA-256 |

管理员数据目录使用首行为 `tenant,region,quarter,amount_fen` 的常规 CSV 文件，文件上限 4 MiB。Runner 读取同租户、同区域的 Q2 和 Q3 行，去掉租户列，将筛选结果的摘要和任务签发时的摘要比对。金额单位为分，每行绝对值最多 10 亿分，最多 10 万行。增长率按 `(Q3-Q2) × 10000 / abs(Q2)` 向零截断，单位为基点，Q2 为零时返回 `null`。

每次分析独占一个沙箱。配置固定为 `disabled`、空凭证授权、512 MiB、1 CPU、256 PID 上限、90 秒沙箱 TTL 和 30 秒命令期限。容器镜像摘要与后端校验通过后，Executor 以低权限启动 `python3 -I -c`。程序通过 stdin 接收最多 32 KiB 一帧的数据。Runner 并发订阅输出，断流后按最后完整序号续读，最多连接三次。遇到 `gap`、缺少退出事件、超时或超限时拒绝发布。stdout 上限 4 KiB，必须恰好包含三个独立整数字段。服务端复核行数与金额，只把可信计算出的结构化结果写入回执。

## 部署和管理

配置文件默认位于 `/etc/agentbox/tasks.json`。任务服务、审批方的可信入口及投递程序使用相同的配置和 PostgreSQL 数据库。将 `AGENTBOX_TASK_DSN` 只提供给这些进程。服务启动时读取配置，运行期用 `revoke` 撤销已签发任务。为 Harness 配置独立低权限 Unix 账户，只授予任务 socket 所在目录的遍历权限和 socket 读写权限。管理 socket、源 CSV、数据库和投递 socket 仅由可信服务访问。

以下示例使用预先配置的 runsc rootfs，假定工具调用进程 UID 为 1001、通信组 GID 为 2001。实际部署按主机账号设置。切换到 containerd 时将 `backend` 设为 `containerd`，同时配置可信的 `image` 引用和 `image_digest`（`sha256:` 加 64 位十六进制）。建议使用固定摘要的镜像引用。

```json
{
  "socket": "/run/taskbox/tools.sock",
  "socket_group": 2001,
  "agentbox_socket": "/run/agentbox/api.sock",
  "mailbox_socket": "/run/task-mail/mail.sock",
  "backend": "runsc",
  "principals": {
    "analyst": {"uid": 1001, "tenant": "a", "region": "east", "role": "analyst"},
    "supervisor": {"uid": 1002, "tenant": "a", "region": "east", "role": "supervisor"}
  },
  "datasets": {
    "east_sales": {
      "tenant": "a", "region": "east", "version": "v3",
      "path": "/srv/task-data/sales.csv", "recipient": "manager@example.invalid"
    }
  }
}
```

`-actor` 由已完成身份验证的可信管理入口指定。创建 socket 前准备好上级目录。运行 `init` 创建表，然后在单独进程中运行 `serve`。

```bash
bin/task-runner init
bin/task-runner serve
```

`issue` 输出包含任务密钥的 JSON 票据。通过受保护的管道把票据传入对应用户的 `examples/sales_agent.py` 标准输入。Harness 输出任务 ID、分析结果和报告摘要。审批操作要求主管复核实际报告内容，并提供与之匹配的摘要。

```bash
bin/task-runner issue -actor analyst -dataset east_sales -ttl 15m
bin/task-runner inspect -task "$TASK_ID"
bin/task-runner approve -task "$TASK_ID" -actor supervisor -digest "$REPORT_DIGEST"
bin/task-runner deliver -task "$TASK_ID"
```

需要拒绝审批时使用 `reject`，参数同 `approve`。使用 `bin/task-runner revoke -task "$TASK_ID"` 撤权。运行中的分析每 200 毫秒检查一次授权，撤权时取消执行。结果发布事务再次检查授权和尝试号。

## 失败和恢复

| 情况 | 服务行为 |
| --- | --- |
| 相同任务、轮次、序号和原始调用 | 读取已提交回执。输入摘要或调用 ID 冲突返回 409 |
| 另一个操作正在执行 | 返回 `409 TOOL_RUNNING`。进程崩溃后，持有原始调用的客户端可在 150 秒后用同一请求取得新尝试号。旧尝试的结果提交会被回滚 |
| 认证失败、跨区域、未授权操作 | 返回 403。请求格式错误返回 400，额度耗尽返回 429 |
| 程序异常、错误汇总或多余字段 | 返回 422。可用新一轮工具调用修正程序 |
| 数据库、沙箱或数据流暂时不可用 | 返回 503。对原操作先核对回执，确认失败后使用新尝试重新计算 |
| 审批并发或重放 | 任务行锁串行化决策。同一事务写入审批、审计和唯一投递记录 |
| 审批通过后撤权 | 发送认领前重新检查任务状态、申请人、主管、有效期、收件人和摘要。撤权优先提交时，待发送记录进入 `blocked` |
| 已发送但回执丢失 | 记录 `outcome_unknown`，随后按相同 `delivery_id` 查询。核对编号、收件人和摘要后才记为 `sent` |

`bin/task-runner deliver` 每次扫描最多 32 条待处理记录，包括超过 30 秒的 `sending`。恢复路径只查回执，查不到时保留待核对状态，交由操作员核对。投递端通过私有 Unix Socket 提供 `POST /deliveries` 和 `GET /deliveries/{delivery_id}`。提交体包含 `delivery_id`、`digest`、`report`，回执包含 `delivery_id`、`digest`、`recipient`、`receipt`。实验中的[模拟收件箱](../tests/task_flow.py)在本地内存记录投递并注入响应丢失。

[任务服务源码](../internal/task) · [Python Harness](../examples/sales_agent.py) · [验收数据](validation.md)
