# 通过 MCP 运行仓库修复任务

AgentBox 给一个编程任务分配一份授权文件清单。模型可以查看源码、提交文本编辑并运行命令。显式编辑保存在工具服务内存中，每次试跑都从这份内容启动独立沙箱。宿主机的原始仓库保持原样，调用方可以审阅变更、生成补丁或重新验收。

## 快速体验

需要 Linux x86_64、Cgroups v2、Docker、Go 1.25+、Python 3.10+、Git 和 make。Python 环境使用 uv，或使用带 venv 和 pip 的 Python。实验脚本通过 Docker 启动特权实验容器，在容器内运行独立的 containerd 和 runsc。运行前可检查[部署要求](deployment.md)。

```bash
make lab
make coding
```

`make coding` 用官方 Python MCP 客户端连接 Go 服务。示例项目按购买数量计价，折扣应从第 10 件开始生效。原始测试在第 10 件失败。客户端搜索并修改 `pricing.py`，再在独立沙箱运行测试。监督程序在宿主机计算 50 个期望值，逐个比较沙箱返回的结果。最后取消一个已运行的命令，并检查进程、挂载、网络、Cgroup 和 containerd 资源。

终端打印 `artifacts/coding/agentbox-code.*/`，其中 `shop.patch` 是可审阅的统一差异，`report.json` 给出拒绝检查、独立试跑 ID、退出码和回收记录。流程还会修改一份 17,002 行、包含 32 KiB 字符串的配置文件，验证 `settings.patch` 能通过 `git apply --check`，并在新沙箱中检查修改后的值。默认使用确定性的编辑操作，首次准备依赖后可在本地运行。

## 接入自己的仓库

可信的任务发起方选定仓库、文件名和权限。将清单保存在模型及项目进程写不到的目录。下面的命令读取已有文件并输出相对路径、SHA-256 与编辑授权。

```bash
umask 077
agentbox-mcp manifest -root /srv/reviews/checkout \
  -edit src/cart.py -edit src/pricing.py -read tests/test_cart.py \
  > /srv/reviews/grants/cart.json

agentbox-mcp -root /srv/reviews/checkout \
  -manifest /srv/reviews/grants/cart.json -socket /run/agentbox/api.sock
```

第二条命令使用标准输入输出与 MCP 客户端交换 JSON-RPC。运行它的可信进程需要访问 AgentBox 管理 socket。调用方可以追加 `-manifest-sha256 HEX` 固定清单的原始字节，或追加 `-expected-digest sha256:...` 要求 containerd 返回指定镜像摘要。前者由 MCP 服务读取清单时核验。上传源码前，服务核对运行状态、资源限制、禁网策略、空凭证授权和可选镜像摘要。默认镜像与平台由管理员选定。

### 导出供审阅的补丁

[命令行客户端](../examples/review.py) 可以代为启动 MCP 服务。先按文末说明配置模型，再从 AgentBox 项目目录运行。把 `--check` 放在最后，其后的参数原样传给断网沙箱。

```bash
uv run --no-project --with mcp==1.30.0 python examples/review.py \
  --server ./bin/agentbox-mcp --root /srv/reviews/checkout \
  --manifest /srv/reviews/grants/cart.json \
  --prompt '将批量折扣的生效门槛改为含第 10 件，并运行单元测试。' \
  --output /srv/reviews/result-01 \
  --check python3 -m unittest discover -s tests
```

客户端在第二个 MCP 进程中重新加载同一清单，重放编辑并比较变更内容。验收命令只能修改本次运行的临时副本。客户端把 `proposed.patch` 和 `review.json` 写到仓库之外的新目录。检查失败时仍保存补丁并以非零状态退出。输出含源码和命令结果，应按仓库的保密等级保存。

把 `--prompt` 换成 `--edits /srv/reviews/result-01/review.json`，同时选择新的输出目录，即可重放已有操作。该模式使用本地文件，无需模型密钥。客户端先校验原始清单的字节摘要，再通过 MCP 重建补丁。补丁摘要与记录相符后才执行验收命令。清单包含所有输入文件的摘要和权限，修改只读测试或重新格式化清单也需要重新生成审阅记录。记录应和清单一起保存在可信目录中。

也可以用下面的 JSON 指定一组新编辑。此时客户端按当前清单生成第一份带摘要的记录。

```json
{"edits":[{"path":"src/pricing.py","revision":1,"old":"qty > 10","new":"qty >= 10"}]}
```

### 直接调用 MCP

在可信的 Python 监督程序中可使用[示例客户端](../examples/coding_agent.py)。下面的代码通过 `mcp==1.30.0` 发起调用，运行环境需要包含项目所需依赖。

```python
import asyncio
from examples.coding_agent import connect, invoke

async def review():
    args = ["-root", "/srv/reviews/checkout",
            "-manifest", "/srv/reviews/grants/cart.json"]
    async with connect("agentbox-mcp", args) as session:
        file = await invoke(session, "read_file", path="src/pricing.py")
        await invoke(session, "replace_text", path="src/pricing.py",
                     revision=file["revision"], old="qty > 10", new="qty >= 10")
        run = await invoke(session, "run_command", args=["python3", "-m", "unittest"])
        edits = await invoke(session, "changes")
        return run, edits

result, proposed = asyncio.run(review())
```

| 工具 | 参数 | 行为 |
|---|---|---|
| `list_files` | 可选 `prefix` | 显示相对路径、是否可编辑、版本和字节数 |
| `read_file` | `path`、可选 `start` 与 `lines` | 行号从 1 开始，每次最多 200 行、24 KiB，`next=0` 表示读到末尾 |
| `search` | `query`、可选 `prefix` | 按字面量匹配，返回前 40 处的位置和行摘要 |
| `replace_text` | `path`、`revision`、`old`、`new` | 按版本替换唯一匹配的文本，成功后版本递增 |
| `run_command` | `args` | 在 `/work` 执行参数数组，返回 `run_id`、退出码、原因与合并输出 |
| `changes` | 可选 `original` | 仅返回发生变化的可编辑文件和基线摘要。默认返回新内容，`original=true` 返回同一组文件的授权原文。示例只让监督程序调用 |

### 谁持有哪些权限

```mermaid
flowchart LR
  U[可信任务发起方] -->|授权清单| M[agentbox-mcp]
  L[模型] -->|工具选择与参数| H[可信 Harness]
  H <-->|MCP stdio| M
  M -->|创建与停止| A[AgentBox 管理服务]
  M -->|一次性工作区与命令| A
  A --> E[独立断网沙箱]
  M -->|显式编辑| H
  H -->|原始源码与获准变更| V[独立验收沙箱]
  V -->|逐项结果| H
```

- 宿主机只在建清单和加载时读源码。使用 Linux `openat2`、`O_PATH` 和文件元数据校验，拒绝路径穿越、跨挂载、符号链接、多链接文件、FIFO 和设备文件。验证后经文件描述符打开同一 inode，加载时复核清单摘要。文件变化需要重新授权。
- 每份清单最多 512 个 UTF-8 文本文件，单文件 512 KiB，总计 4 MiB。相对路径最多 240 字节、16 层，支持字母、数字、组合字符、空格和 `_.+@-/`，拒绝 `.git` 路径段。清单中的全部内容对任务可读，授权前应排除个人密钥、配置和其他敏感文件。
- 一个 stdio 连接服务一个任务，存活 15 分钟，串行处理工具。最多 64 次常规调用，其中试跑至多 12 次。并发请求返回忙，读取变更保留独立入口。进程退出后内存中的编辑释放，监督程序应提前取得变更。
- 审阅端独占复验连接，用两次 `changes` 导出编辑前后的文本，逐文件核对路径和基线摘要。单次显式编辑的补丁生成共 3 次工具调用，验收命令另计。未编辑文件共享原文，改写后服务最多额外保留 4 MiB 原文。模型仍按页读取文件。
- 单次试跑使用 512 MiB、1000m CPU、256 PID、90 秒沙箱 TTL。工作区只在第一条命令前初始化一次。命令以独立低权限 UID 运行，标准输入关闭，限时 30 秒。接收上限为 64 KiB，输出出现缺口或超限时返回工具错误。取消通过 MCP 请求 ID 传播，清理使用独立期限。失去管理服务时由 TTL 或重启回收兜底。
- `run_command` 允许执行任意沙箱内程序。程序对临时文件的写入只在本次运行内生效。需要后续命令共享状态时，可信管理员可使用[原生会话和 PTY](api.md)。MCP 接口只导出显式编辑，并且校验授权、基线摘要与目标文件。
- 示例模型密钥保存在宿主机监督程序中。模型能接收获准读取的代码和工具输出，接入外部模型前需确认这些数据允许发往所选服务。模型工具列表只包含当前任务的五个操作，镜像选择、管理 socket、宿主机命令、任意路径访问与授权变更均由可信程序控制。

## 在公开项目上验证

[验收案例与耗时分布](review.md) · [模型轨迹](evidence/coding/regression/report.json) · [KVM 重放与 pytest 输出](evidence/coding/kvm.json)

```bash
make report   # 离线重建补丁、复算数据并生成交互报告
make flask    # 校准原始版本与参考补丁
make replay   # 校准并重放两种条件下的 18 份编辑记录
```

`make report` 只读取已提交的文本和 JSON。三份[原始文件](evidence/coding/base)来自下表固定提交，按清单核对 SHA-256。[离线检查器](../tests/recordings.py)按版本还原 53 次文本替换，核对每次 MCP 返回的文件版本、路径、编辑权限和字节数对应的摘要，再重建 18 份统一差异。按内容去重后共 17 份补丁，4992 原始仓库组的第二和第三次尝试结果相同。离线报告采用已记录的用例结果。重新运行 pytest 可使用 `make replay`。

`make flask` 和 `make replay` 首次从 Hugging Face、GitHub 与 PyPI 拉取固定内容，使用[文件锁定清单](../tests/flask.lock.json)中的 SHA-256 验证。DuckDB 1.5.6 在宿主机读取 Parquet。Flask 的第三方依赖在实验镜像内离线装配。测试在 gVisor 内执行。可用 `AGENTBOX_PYTHON` 指定已安装 MCP 和 DuckDB 的 Python，缓存完整后可离线重放。

选择 [SWE-bench Lite 的 test 集](https://huggingface.co/datasets/SWE-bench/SWE-bench_Lite/tree/b0dde1093fe417d83b7184254edf8199c1f0dff5) 中 `repo == pallets/flask` 的全部三个任务。每个任务只导入固定提交的 `src/` 和 `tests/`，编辑授权限定为 `src/flask/` 内的 Python 源文件。运行环境是 Python 3.13、pytest 8.4.2 和对应 Werkzeug 版本。这里报告的是 AgentBox 的子集实验，未运行完整 300 题或官方镜像评分流程。

| 任务 | 原始提交 | 原代码失败 | 参考补丁通过 | 原始仓库 | 提供回归测试及用例名 |
|---|---|---:|---:|---:|---:|
| [4045 蓝图命名](https://github.com/pallets/flask/pull/4045) | [d8c37f4](https://github.com/pallets/flask/tree/d8c37f43724cd9fb0870f77877b7c4c7e38a19e0) | 2 | 52/52 | 0/3 | 3/3 |
| [4992 配置文件读取](https://github.com/pallets/flask/pull/4992) | [4c288bc](https://github.com/pallets/flask/tree/4c288bc97ea371817199908d0d9b12de9dae327e) | 1 | 19/19 | 0/3 | 3/3 |
| [5063 命令行路由表](https://github.com/pallets/flask/pull/5063) | [182ce3d](https://github.com/pallets/flask/tree/182ce3dd15dfa3537391c3efaf9c3ff407d134d4) | 2 | 57/57 | 0/3 | 2/3 |
| **合计** | | **5** | **128/128** | **0/9** | **8/9** |

**实验方法。** 每题每组尝试三次，每次新建工具服务。两组使用相同模型 `gpt-6-luna` 和默认采样配置，最多 20 轮，每轮一个工具调用。先跑原始仓库组，再跑公开回归测试组。两组均提供 issue 文本，第二组额外应用公开的 `test_patch` 并给出 `FAIL_TO_PASS` 用例名。参考实现仅用于校准。小样本、顺序执行和两种测试信息同时变化限制了结论范围。

**判定方法。** 每次提交后，在新目录重建固定提交与公开测试，仅接受清单授权的源码变更。另起服务与沙箱执行验收。宿主机检查测试清单、单项结果、退出码和输出完整性。数据集列出 5 个 `FAIL_TO_PASS` 和 122 个 `PASS_TO_PASS` 键。其中两个参数化名称被空格截断，一个键对应两条实际用例。按[具体参数展开](../tests/coding_flow.py)后共 128 条。缺失、额外、跳过、错误退出和形成不了完整报告均无法通过。候选 Python 代码与 pytest 在验收沙箱中共享进程，此方法适用于开发回归。评估主动伪造测试结果的代码时，应使用沙箱外持有期望值的独立检查器。

**执行结果。** 原始仓库组有 81 次模型发起的 MCP 调用，回归测试组有 104 次。185 次都返回了结构化工具结果，其中包含命令的非零退出码。两组加上校准和验收，共回收 61 个沙箱。编辑回放只重放成功的 `replace_text`，逐份复核补丁 SHA-256、通过数和失败用例名。它复现的是编辑和验收结果，模型生成过程使用当次真实轨迹。

**构建与重放。** 模型采集使用的 AgentBox 与 MCP 二进制摘要前缀分别为 `4d2d9c1a`、`671c39b5`。公开的独立重放记录来自 [ce7bc9f](https://github.com/lilong555/agentbox/tree/ce7bc9fedd16cb313a1dcba9fbdd85aaa4beeddd)，分别为 `ff5c640e`、`a5a7dbb1`。两组重放共使用 30 个沙箱，其中 12 个用于校准、18 个用于补丁验收。原始记录和重放记录分别保留二进制与实验镜像的完整摘要。

**失败案例。** 4992 的 issue 举例使用 `mode="b"`，测试要求 `text=False`。只读 issue 的三次尝试均未通过该接口检查。5063 含测试组的[第一次尝试](evidence/coding/regression/pallets__flask-5063-1.edits.json)中，模型试跑命令的退出码是 0。独立验收中，主机列和子域列的两项新增检查通过，`test_simple` 与 `test_sort` 从通过变成失败，最终为 55/57。对照[第二次尝试](evidence/coding/regression/pallets__flask-5063-2.edits.json)可以检查默认路由输出如何保持兼容。

[原始仓库轨迹](evidence/coding/issue/report.json) · [回归测试组轨迹](evidence/coding/regression/report.json) · [编辑记录与 Flask 许可](evidence/coding) · [原始仓库重放](evidence/coding/issue/replay.json) · [回归组重放](evidence/coding/regression/replay.json)

## 使用自己的模型

在可信宿主机进程配置 `AGENTBOX_MODEL_URL`、`AGENTBOX_MODEL` 和 `AGENTBOX_MODEL_KEY`。示例调用兼容 Responses API 的 `/responses` 端点，会消耗模型额度。以下命令分别运行小型演示、原始仓库组和公开回归测试组。

```bash
bash scripts/coding-lab.sh --model
bash scripts/coding-lab.sh --flask --model --attempts 3
bash scripts/coding-lab.sh --flask --model --with-regressions --attempts 3
```

`artifacts/flask/` 中保留每次尝试的变更、补丁、工具状态和验收结果。公开报告省略原始对话与模型密钥，记录输入输出摘要、调用时长、次数和运行 ID。可通过 `AGENTBOX_LAB_PLATFORM=kvm` 使用有 KVM 支持的主机，或通过 `AGENTBOX_LAB_BACKEND=runsc` 运行直接后端。
