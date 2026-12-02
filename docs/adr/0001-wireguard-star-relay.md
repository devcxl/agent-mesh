# ADR-0001: WireGuard 星型中继取代自研 P2P 组网

- 状态：已采纳
- 日期：2026-12-03
- 关联：[架构总览](../architecture/overview.md)、[Hub 设计](../architecture/hub.md)、[Node 设计](../architecture/node.md)

## 背景

早期方案设计了 `wg_networks`、`wg_peers`，由控制面自建 IPAM、拓扑广播与公网中继，试图实现设备间 P2P 直连。评审后确认这是最大的工程黑洞：

- NAT 穿透需要 STUN / ICE / DERP 级别的完整实现，家庭宽带、企业网、5G CGNAT 组合下不可控；
- 笔记本/手机切换网络后出口 IP 漂移，纯数据库记录 `public_endpoint` 无法稳定打洞；
- 手机端后台会冻结非系统 VPN 的 UDP 隧道，直连审批不可靠；
- `wireguard-go` netstack 的虚拟 IP 仅存在于进程内部，宿主机网络栈不可见，无法支持浏览器预览等场景。

## 决策

采用 **Hub-and-Spoke 星型拓扑**：

- 虚拟网段 `10.66.0.0/16`，公网 Hub 固定占用 `10.66.0.1`；
- 每台设备只配置 **1 个 Peer（Hub）**，`AllowedIPs = 10.66.0.0/16`，`PersistentKeepalive = 25`，监听/连接使用 `443/UDP`；
- Hub 使用 Linux 内核 `wg0`（`wgctrl-go` 热增删 Peer），开启 `ip_forward` 做三层转发；
- nftables 默认拒绝，按 `devices.acl_role` 放行最小互通集合；
- 业务 API 只监听内网 `10.66.0.1:7443`；公网仅暴露一次性入网注册与客户端鉴权网关；
- 节点间所有跨设备流量经 Hub 转发，不再尝试直连。

## 后果

**正向**

- 删除自研打洞、拓扑广播、多中继调度等大部分网络工程量；
- 任意能发出 UDP 的网络环境都能接入，切换 Wi-Fi/蜂窝自动重连；
- 设备间通信对上层协议完全透明（gRPC / MCP / Ollama 直接跑在内网 IP 上）。

**代价**

- 跨设备流量多一跳，增加约 20–50ms——相对 LLM 首字延迟（500ms–3s）可忽略；
- Hub 承接双倍带宽：大文件（附件、日志、Git Patch）改为对象存储预签名直传（ADR-0006）；
- Hub 成为单点故障：通过无状态设计 + 数据库备份 + Hub 密钥离线备份 + 域名切换，把 RTO 压到 5 分钟内。

## 备选方案

| 方案 | 否决原因 |
|---|---|
| 自研 P2P（STUN/ICE/DERP） | 工程量与维护成本远超收益，移动端不可控 |
| Tailscale / Headscale | 放弃完全自主可控与私有化部署，依赖第三方控制面 |
| 纯用户态 Hub 中继（wireguard-go netstack） | 转发消耗内存拷贝与 GC，Hub 并发场景性能差 |
