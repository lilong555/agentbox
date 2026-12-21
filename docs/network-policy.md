# 网络策略

每个沙箱独立保存 `network_policy`，创建时确定策略，运行期间通过 API 或 CLI 完整替换。网络机制由 CNI、nftables 和 Egress Proxy 强制执行，策略对象决定当前沙箱可访问的域名。

## 模式与规则

| `mode` | 默认动作 | `egress` 规则 |
| --- | --- | --- |
| `disabled` | deny | 空；所有出站和 broker 请求被拒绝 |
| `allowlist` | deny | allow 放行，deny 拦截；deny 优先 |
| `public` | allow | 空；允许通过域名访问公网 HTTP/HTTPS |
| `denylist` | allow | deny 拦截匹配域名 |

策略采用 `mode` 和 `egress` 两层描述：模式确定默认动作，规则表达目标与动作。每个对象最多 256 条规则，规则顺序无关。非法模式、动作、目标，以及与模式冲突的规则，会在分配资源或替换策略前被拒绝。

```json
{
  "mode": "allowlist",
  "egress": [
    {"action": "allow", "target": "pypi.org"},
    {"action": "allow", "target": "*.pythonhosted.org"},
    {"action": "deny", "target": "private.pythonhosted.org"}
  ]
}
```

目标使用小写域名或 `*.` 子域通配符。`*.example.com` 匹配 `api.example.com` 和 `v1.api.example.com`，根域 `example.com` 单独列出。URL、端口、路径、IP/CIDR、单独 `*` 及标签中间的通配符会被拒绝。国际化域名使用 ASCII Punycode。

所有联网模式统一校验地址与协议：请求使用域名和 HTTP 80 / HTTPS 443；DNS 返回的所有 IP 都须通过公网检查；私网、回环、链路本地、云元数据、Azure 平台虚拟地址及保留地址被拦截。代理以固定解析 IP 建连，HTTPS 校验目标与 TLS SNI。该设计支持包管理器与 Git HTTPS；Git SSH、原始 TCP/UDP、IP 字面量目标需要使用其他已定义的传输入口。

Disabled 关闭沙箱出站能力。沙箱内部回环和宿主机管理 Unix Socket 保持可用，代码可继续执行离线计算；代理端口仍可返回拒绝响应，外部 DNS 解析与上游连接在策略入口停止。

## 管理员默认值

`deploy/config.example.json` 默认采用 Public Internet：

```json
{"network_policy":{"mode":"public"}}
```

创建请求省略 `network_policy` 时，复制管理员默认策略。显式传入空 allowlist 则拒绝所有普通出站：

```json
{"network_policy":{"mode":"allowlist"}}
```

配置保留 `allowed_domains` 读取能力，其语义是 allowlist。`network_policy` 与非 null 的 `allowed_domains` 选择其中一种。两项均省略时使用空 allowlist。请求使用管理 Unix Socket 的管理员权限，可以显式选择四种模式；管理员默认值用于请求继承。对外控制面负责将租户权限映射成可提交的策略。

## 创建与查询

```bash
agentbox create --network public
agentbox create --network disabled
agentbox create --network allowlist --allow-domain pypi.org --allow-domain '*.pythonhosted.org'
agentbox create --network denylist --deny-domain example.com --deny-domain '*.example.com'
agentbox inspect SANDBOX_ID
```

API：

```bash
curl --unix-socket /run/agentbox/api.sock -H 'Content-Type: application/json' \
  -d '{"network_policy":{"mode":"public"},"ttl_seconds":1800}' \
  http://agentbox/v1/sandboxes
```

创建、查询与列表返回实际 `network_policy`。策略与沙箱状态一起持久化，恢复后的终态记录保留策略供排查。

## 在线替换

```bash
agentbox network --network disabled SANDBOX_ID
agentbox network --network denylist --deny-domain '*.example.com' SANDBOX_ID

curl --unix-socket /run/agentbox/api.sock -X PUT -H 'Content-Type: application/json' \
  -d '{"mode":"allowlist","egress":[{"action":"allow","target":"pypi.org"}]}' \
  http://agentbox/v1/sandboxes/SANDBOX_ID/network-policy
```

接口完整替换规则，返回更新后的沙箱对象。更新与停止由同一生命周期锁串行化，采用最后一次成功更新的策略。每次替换创建独立策略快照和 HTTP 连接池，并撤销旧策略中的请求、上游连接及 CONNECT 隧道。成功返回表示新策略已安装、旧连接已回收；正在运行的网络操作应由调用方按需重试。

状态持久化在激活前完成。写入失败时撤销出站并回收沙箱；进程崩溃时由已有启动恢复机制清理遗留实例。输入验证失败保持当前策略，终态沙箱返回冲突错误。IP 地址重新分配时安装新绑定，连接池与权限随绑定生命周期释放。

## 凭证与敏感任务

Broker 固定上游 URL、方法和认证头。代理校验网络策略对真实上游域名的访问权限，再核对该沙箱的路由授权与剩余额度。`disabled` 拒绝所有代发。凭证读取与认证头注入始终发生在宿主机。

以下创建请求允许公网访问，并且仅能使用管理员预先配置的 `model` 路由 2 次。

```json
{
  "network_policy": {"mode": "public"},
  "credential_routes": [{"name": "model", "max_calls": 2}]
}
```

- `credential_routes: []` 关闭所有代发。旧管理客户端省略字段或传 `null` 时，按真实上游域名授予已配置的路由。受限任务固定传空数组。
- 名称必须有效且唯一，`max_calls` 为正整数。代理在放行时原子扣减额度，上游调用失败也会占用一次。沙箱查询展示初始授权，网络策略更新保留已有消耗。
- `DELETE /v1/sandboxes/{id}/credential-routes` 撤销全部代发权限，关闭原绑定的连接和隧道。重新开放公网仍保持空授权。授权随实例到期失效。

Public Internet 与 Denylist 允许代码向获准公网目标发送数据。敏感任务可采用 Disabled，或通过 Allowlist 仅授权处理所需的可信服务。
