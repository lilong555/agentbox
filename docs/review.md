# 试跑退出码为 0，为什么补丁仍会被拒绝？

**在 18 次 Flask 修复尝试中，模型提交前的最后一条命令有 14 次返回 0，其中 6 次没有通过独立验收。** 这 14 次尝试里有两次产生了相同补丁。按补丁 SHA-256 去重后，13 份中有 5 份验收失败。

AgentBox 将模型试跑与提交验收分开。模型可以选择命令、修改临时文件和检查自己关心的行为。提交时，监督程序从固定版本重建工作区，只接收授权源码的显式编辑，在新的断网沙箱执行指定测试。两次运行使用不同的工作区、进程和凭证授权上下文。

## 追踪一份破坏默认输出的补丁

[Flask 5063](https://github.com/pallets/flask/pull/5063) 要让 `flask routes` 显示路由对应的域名或子域。固定版本为 [182ce3d](https://github.com/pallets/flask/blob/182ce3dd15dfa3537391c3efaf9c3ff407d134d4/src/flask/cli.py#L1021)。模型拿到了 issue、代码、公开回归测试和相关用例名。

[第一次尝试](evidence/coding/regression/report.json#L1062)中，模型先列目录、搜索和读取代码，再提交一次编辑。这份[补丁](evidence/coding/regression/pallets__flask-5063-1.edits.json)给每一行都加了一列。普通路由没有子域时，第一列填入 `(default)`。

```diff
-    headers = ("Endpoint", "Methods", "Rule")
+    headers = (domain_type, "Endpoint", "Methods", "Rule")
```

随后一次试跑命令的退出码为 0。独立验收和原版各通过 55 项，两次失败的用例却完全不同。

| 用例 | 原版 | 第一次提交 | 第二次提交 |
|---|---|---|---|
| `test_subdomain` | 失败 | 通过 | 通过 |
| `test_host` | 失败 | 通过 | 通过 |
| `test_simple` | 通过 | 失败 | 通过 |
| `test_sort` | 通过 | 失败 | 通过 |
| 其余 53 项 | 全部通过 | 全部通过 | 全部通过 |
| **总计** | **55/57** | **55/57** | **57/57** |

[pytest 输出与逐项记录](evidence/coding/kvm.json#L216)显示，原有测试按行首的 endpoint 比较顺序。`test_simple` 期望 `aaa_post`，实际读到 `(default`。`test_sort` 期望 `static`，实际读到 `(defau`。两项失败都源自行首多出的内容。

[第二次尝试](evidence/coding/regression/pallets__flask-5063-2.edits.json)只在存在相关路由时显示额外列，保留普通路由的表头与输出顺序。

```python
columns = []
if any(rule.host is not None for rule in rules):
    columns.append(("Host", lambda rule: rule.host or ""))
if any(rule.subdomain for rule in rules):
    columns.append(("Subdomain", lambda rule: rule.subdomain or ""))
```

57 项全部通过。代码审阅还需关注复杂度。这个候选实现遍历规则时，反复用 `rules.index(rule)` 线性查找位置，处理大量路由时可能需要二次时间。

## 两组记录怎么读

每组包含 SWE-bench Lite 的全部 3 个 Flask 任务，每题 3 次独立尝试。18 次均在最后一次编辑后执行了一条命令，随后提交。每次尝试只统计这最后一条试跑命令。

| 模型可见信息 | 尝试 | 最后退出码为 0 | 其中验收通过 | 其中验收失败 |
|---|---:|---:|---:|---:|
| [issue 和原始仓库](evidence/coding/issue/report.json) | 9 | 5 | 0 | 5 |
| [再提供公开回归测试和用例名](evidence/coding/regression/report.json) | 9 | 9 | 8 | 1 |
| **合计** | **18** | **14** | **8** | **6** |

原始仓库组的 5 次分歧来自配置文件读取和路由输出。配置任务的 issue 举例用 `mode="b"`，公开测试要求 `text=False`。路由任务在原有检查通过时，仍可能缺少新增用例要求的输出。轨迹保留命令参数摘要、退出码与用时，原始命令的测试覆盖范围未知。

统计来自 AgentBox 自定义环境下的小样本，两个条件同时改变了测试内容与提示。独立验收检查用例集合、逐项结果、进程退出和输出完整性。候选源码与 pytest 在沙箱内共享进程。处理主动干扰评测的任务时，可参考[计价示例](coding.md#快速体验)，由宿主机独立计算期望值。

## 等待时间花在哪里

| 步骤 | 调用次数 | P50 | P95 | 累计 |
|---|---:|---:|---:|---:|
| 模型请求，含结束操作 | 203 | 2,858 ms | 6,709 ms | 707.205 s |
| 命令试跑 | 31 | 2,333 ms | 2,889 ms | 75.459 s |
| 列目录、搜索、读取与编辑 | 154 | 2 ms | 5 ms | 0.415 s |

时间取自监督程序的单调时钟，按每次请求四舍五入到整毫秒后统计。命令试跑含创建沙箱、上传、命令执行和销毁。文件工具只访问授权的内存快照。校准、独立验收和任务初始化另计。模型服务、命令内容和可用硬件都会影响这些结果。

## 复验

```bash
make report                                  # 离线重建补丁并复算表中数据
make lab                                     # 准备 Linux 沙箱环境
make replay                                  # 在 ptrace 上重放并运行验收
AGENTBOX_LAB_PLATFORM=kvm make replay        # 具备 /dev/kvm 时运行
```

离线打开 `artifacts/agentbox-report.html`，选择“仓库修复”，点选任一次尝试即可查看完整补丁、失败用例和工具顺序。18 次编辑记录分别在 [ptrace](evidence/coding/regression/replay.json) 与 [KVM](evidence/coding/kvm.json) 上重放，补丁摘要、通过数与失败清单均与原始记录一致。重放使用已保存的编辑，模型调用只发生在采集阶段。

[实验环境与输入版本](coding.md#在公开项目上验证) · [独立验收实现](../tests/coding_flow.py) · [离线重建与统计](../tests/recordings.py) · [Flask 许可证](evidence/coding/FLASK-LICENSE.txt)
