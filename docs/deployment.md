# 部署与演示

## 实验环境

```bash
make lab
make integration
```

`prepare-lab.sh` 固定 gVisor `release-20261130.0` 并校验 SHA-512，构建 CNI `v1.6.2` 的 `ptp` 和 `host-local`，从固定 digest 的 Python 镜像导出 rootfs。官方 gVisor 发行包包含 `runsc` 和 `gvisor-bin/`，安装时保持它们的相对路径。

验收容器使用独立网络命名空间与私有 Cgroup 命名空间。实验中的 rootfs CA、DNS 映射和模拟凭证仅写入临时容器。输出证据保存在项目 `artifacts/`。镜像与下载缓存在本地供下次复用。

当前 WSL2 内核的嵌套 systrap 路径出现 seccomp notify `EBUSY`，实验默认 ptrace。正式部署可选择 systrap 并运行同一套验收。

## 原生 Linux 部署

准备 Go 1.24+、Cgroups v2、`iproute2`、`nftables`、CNI 插件和完整 gVisor 发行目录。以 root 安装：

```bash
make build
install -m 755 bin/agentbox /usr/local/bin/agentbox
install -d -m 700 /etc/agentbox /var/lib/agentbox /run/agentbox
install -d -m 755 /opt/gvisor /opt/cni/bin /var/lib/agentbox/rootfs
tar --zstd -xf .cache/gvisor.tar.zstd -C /opt/gvisor
install -m 755 bin/ptp bin/host-local /opt/cni/bin/
tar -xf .cache/rootfs.tar -C /var/lib/agentbox/rootfs
install -m 600 deploy/config.example.json /etc/agentbox/config.json
agentbox doctor --config /etc/agentbox/config.json
agentbox serve --config /etc/agentbox/config.json
```

选择独立网段并设置默认 `network_policy`。示例配置采用 `public`，适合通用 Coding Agent；敏感任务可选择 `disabled` 或 `allowlist`，四种模式的配置见 [网络策略](network-policy.md)。默认网段为 `10.83.0.0/16`，代理端口为 18080。防火墙按沙箱 veth 绑定规则；已有宿主机安全策略也会参与最终判断，应允许该接口到对应代理端口的流量。

配置中的 `cgroup_root` 必须位于可委派的 Cgroups v2 层级，父级需允许启用 cpu、memory、pids 控制器。常规 systemd 主机可使用默认 `/sys/fs/cgroup/agentbox`；嵌套容器先将容器自身任务移到单独子组，再启用父级控制器，实验脚本包含该步骤。

## systemd

```bash
install -m 644 deploy/agentbox.service /etc/systemd/system/agentbox.service
systemctl daemon-reload
systemctl enable --now agentbox
journalctl -u agentbox -f
```

凭证写入 root 所有、权限 `0600` 的 `/etc/agentbox/secrets.env`，以 `NAME=value` 提供给服务。配置文件引用环境变量名称。`systemctl restart agentbox` 会触发运行沙箱清理，业务控制面可据此重建执行环境。

## 面试演示顺序

创建沙箱后运行 `id` 与 `uname -a`，展示低权限身份和 gVisor 内核视图。创建一个 detached shell，设置环境变量并切换目录，断开后再次连接。运行持续输出或超时命令，展示限额和取消；再查询 `/stats` 对照宿主机与 Sentry 数据。最后运行 `make integration`，查看网络拦截、凭证隔离、OOM 和服务崩溃恢复的机器可读证据。

## 清理

先停止服务，确认所有运行沙箱已经回收，再删除数据目录或测试镜像。`make integration` 的容器自动退出并删除。工作区数据随沙箱终止释放；需要长期保存的任务产物应在停止前通过执行 API 导出。
