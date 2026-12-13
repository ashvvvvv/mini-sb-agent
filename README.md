# mini-sb-agent

基于sing-box的轻量级魔改版内核节点管理客户端，面向内存受限的 NAT VPS / 小内存机器。
目前兼容xboard使用。
单进程即可运行多协议、多节点拓扑。
支持 VLESS Reality / Hysteria2 入站，每个节点可独立选择 direct、Shadowsocks 或 SOCKS5 出站。

## 特性

- **多节点拓扑**：单进程运行任意数量的 VLESS Reality / Hysteria2 入站（支持同类型多节点）
- 所有构建均含 direct 和 SOCKS5 出站，Shadowsocks 出站可按需裁剪
- **节点隔离**：用户、流量统计、出站按节点隔离，面板按节点入账
- **用户热更新**：面板增删用户 / 改限速不断连（delta 同步）
- **双层限速**：面板用户级限速（热更新）+ 进程级总限速，上传 / 下载方向独立
- **面板兼容**：Xboard UniProxy 协议——自动拉取节点配置与用户列表、定时上报流量
- **内存优化**：按拓扑裁剪构建 + 周期内存归还，空闲 RSS 约 14-25MB（视拓扑而定）
- **fail-fast**：能力与配置校验在建实例之前，错误启动即报；路由 final=block，未匹配流量一律阻断

## 内存与体积（实测）

同负载对比（vless + hy2 双节点、直出、面板同步开启、双方均不加内存参数）：

| 版本 | 二进制 | 空闲 RSS |
|---|---|---|
| v0.1.2| 26.9MB | 21.1MB |
| v0.2.0| 24.4MB | 19.5MB（-7.8%） |

> 注：上表二进制为本地同参数构建（RSS 对比口径一致）；release 资产经
> `-s -w` 裁剪，体积见下表。v0.2.0 安装器默认内置内存参数
> （GOMAXPROCS=1  GOGC=70  GOMEMLIMIT=40MiB  GODEBUG=madvdontneed=1  SCAVENGE_EVERY=30s ）可修改，实际占用优于上表，
> 且负载结束后 RSS 可回落。

六构建矩阵（amd64 release 资产体积）：

| 变体 | 体积 | 适用拓扑 |
|---|---|---|
| hy2-direct | 12.7MB | 仅 hy2，直出 |
| hy2-ss | 13.9MB | 仅 hy2，含 SS 出站 |
| vless-direct | 15.2MB | 仅 vless，直出 |
| vless-ss | 16.0MB | 仅 vless，含 SS 出站 |
| vless-hy2-direct | 16.8MB | 双协议，直出 |
| vless-hy2-ss（=全量） | 17.6MB | 双协议，含 SS 出站 |

安装器会读取 topology.json 自动选择最小可用构建，资产缺失时回退全量
ss出站需在topology.json内自行添加

## V2.1 控制面

默认沿用 V1 的 `-panel-url`、`-panel-token`、`-panel-node-id`、`-panel-hy2-node-id` 和 `-topology`。启用 `-panel-v2` 后，面板统一下发拓扑和各入站的用户列表，无需预生成配置。请将 `V2_VERSION` 设为支持 V2 的发布版本，使用一次性入网码安装。

```sh
sh install.sh --panel-v2 --version "$V2_VERSION" \
  --panel-url https://agent.example.com --agent-uid edge-01 \
  --bootstrap-token "$BOOTSTRAP_TOKEN" --state-dir /var/lib/mini-sb-agent \
  --ring-retention 72h --yes
```

- 直接运行时，按 `-panel-token`、`PANEL_TOKEN` 环境变量、`-env-file` 中的 `PANEL_TOKEN` 依次取值。缺少正式凭据时用 `-bootstrap-token` 或 `BOOTSTRAP_TOKEN` 换取并原子写回正式凭据。凭据文件默认是 `<state-dir>/agent.env`，安装器使用 `/opt/mini-sb-agent/env`，权限为 `0600`。
- `-state-dir` 默认是当前目录，安装器默认使用 `/var/lib/mini-sb-agent`。每个 Agent 独占一个持久化目录。`-state-file` 默认是该目录下的 `outbox.json`。`-checkpoint-every` 默认目标周期为 10 秒。`-ring-retention` 默认在磁盘保留 72 小时的已确认批次，超窗缺口可能需要人工核账。
- 用户、限速和同步周期在进程内更新。拓扑变更先校验并写入 `topology.candidate.json`，随后关闭数据通路，持久化末批流量，最多等待 10 秒上报，再以 `75` 退出。systemd / OpenRC 约 2 秒后重启。新进程在 5 秒内检查所有监听，成功后晋升为 `topology.last-good.json`，失败则回退并保留最新用户撤销。相同版本和摘要按失败锁退避，可用 `-retry-topology` 手动重试。
- `nodes: []` 停止代理，保留对账、尾账上报和后续部署。`SIGHUP` 立即同步，`SIGINT` / `SIGTERM` 触发有序退出。

## 安装

### 一键交互（推荐）

```bash
curl -fsSL https://raw.githubusercontent.com/ashvvvvv/mini-sb-agent/master/install.sh | sh
```

交互流程：面板地址 → token → 单个 / 多个节点 → 面板 node ID（**协议自动探测**，
无需手动选择）→ 多节点自动生成 topology.json → 自动选构建 → 安装并启动。

### 非交互

```bash
PANEL="--panel-url https://board.example.com --panel-token 节点密钥"

# 单节点 VLESS Reality
sh install.sh $PANEL --node-mode vless --vless-node-id 1 --yes

# 单节点 HY2
sh install.sh $PANEL --node-mode hy2 --hy2-node-id 2 --yes

# 双节点（vless + hy2）
sh install.sh $PANEL --node-mode both --vless-node-id 1 --hy2-node-id 2 --yes

# 多节点拓扑（本地文件或 URL）
sh install.sh $PANEL --topology-file ./topology.json --yes
sh install.sh $PANEL --topology-url https://example.com/topology.json --yes
```

## 拓扑配置

topology.json 只声明"有哪些节点 + 每个节点的流量向哪上报"（完整示例见
[topology.example.json](topology.example.json)）：

```json
{
  "nodes": [
    { "node_id": "21", "node_type": "vless", "outbound": { "type": "direct" } },
    { "node_id": "22", "node_type": "vless",
      "outbound": { "type": "shadowsocks", "server": "落地IP", "server_port": 8388,
                    "method": "2022-blake3-aes-128-gcm", "password": "base64密钥" } },
    { "node_id": "23", "node_type": "hysteria", "outbound": { "type": "direct" } }
  ]
}
```

- `node_id` / `node_type`：面板上的节点 ID 与协议（vless / hysteria）；
  监听端口、Reality 私钥、用户列表均由面板自动拉取，hy2 证书自动生成
- `outbound` 可选 `direct`、`shadowsocks` / `ss`（server、server_port、method、password）或 `socks5` / `socks`（server、server_port，可选 username、password）。

改出站 / 加减节点：编辑 topology.json 后 `systemctl restart mini-sb-agent`
。面板用户列表的增删改不需要重启，每分钟自动同步。

## 限速

两层限速可叠加（实际速率取较小者），上传 / 下载方向各自独立——
上下行ACK分桶：

- **用户级**：面板用户列表的 `speed_limit`（Mbps），同步时自动应用，
  改限速不断连（热更新）。同一用户在多个节点间共享同一限速值
  （即"该用户总共这么快"，而非每节点各一份）
- **进程级**：`--node-rate-mbps N`（安装参数，0 关闭），
  限制整个进程的总带宽；多节点拓扑下为全部节点共享的总量

TCP 连接按令牌桶节流；hy2 / UDP 采用即时判定，不干扰 QUIC 拥塞控制。
用户级限速所有构建默认启用（`-tags nouserlimit` 可编译裁掉）。

## 安装后

```
/opt/mini-sb-agent/                        程序、env、topology.json、卸载脚本
/etc/systemd/system/mini-sb-agent.service
```

```bash
systemctl status mini-sb-agent
curl --unix-socket /run/mini-sb-agent/stats.sock http://x/stats    # 流量统计
curl --unix-socket /run/mini-sb-agent/stats.sock http://x/health   # 健康检查
/opt/mini-sb-agent/mini-sb-agent capabilities                       # 查看构建能力
/opt/mini-sb-agent/uninstall.sh                                    # 卸载
```

内存调优参数（GOGC / GOMEMLIMIT / GODEBUG / 周期归还）安装器已内置，
无需手动配置；如需微调，编辑 `/opt/mini-sb-agent/env` 后重启服务。

## 从源码构建

```bash
git clone https://github.com/ashvvvvv/mini-sb-agent
cd mini-sb-agent
go build -tags with_utls -o mini-sb-agent ./cmd/mini-sb-agent
```

依赖包含本地裁剪的 sing-box fork（`fork/sing-box/`，经 `go.mod` replace 引入）。
六构建矩阵的构建命令见 `scripts/build.sh`。

## 兼容性

- 支持 Xboard UniProxy V1 和 V2.1 控制面
- Go 1.26+，Linux amd64 / arm64
- 支持 VLESS Reality、Hysteria2 入站和 direct、Shadowsocks、SOCKS5 出站

## 免责声明

本项目基于官方 sing-box 精简改良，仅供学习研究。使用本项目产生的任何
安全性与可靠性后果由使用者自行承担。
