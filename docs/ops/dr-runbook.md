# 灾难恢复与备份运行手册（Hub）

> 适用范围：单机 Hub VPS（PostgreSQL 16 + pgvector）。数据库契约与恢复演练见
> [`docs/database/migrations.md`](../database/migrations.md)；密钥托管见
> [`backup-secrets.md`](backup-secrets.md)；观测见 [`observability.md`](observability.md)。
>
> 目标：在 Hub 整机失联后，用连续 WAL 归档 + 离线保管的 Hub WireGuard 私钥与
> Vault KEK，在 **RTO < 5 分钟**（不含运营商异常 DNS 缓存）内恢复控制面。

## 1. RTO / RPO 目标

| 指标 | 目标 | 达成手段 |
|---|---|---|
| RTO（恢复时间） | **< 5 分钟** | 预置热备机镜像 + 已校验的备份仓库 + 一键恢复脚本 `deploy/backup/restore-drill.sh` |
| RPO（数据丢失窗口） | **≤ 60 秒 WAL** | `archive_mode=on` + `archive_timeout=60`（pgBackRest/WAL-G 连续归档） |
| 备份保留 | full×2 / diff×7 | `deploy/backup/pgbackrest.conf` 的 `repo1-retention-*` |
| 演练频率 | 每周一次（自动）+ 发布前一次 | restore-drill 定时器（见 §6） |

RTO 计时的起点是**恢复脚本开始**，终点是 `hub_startup_reconcile(200, 30)` 成功返回。
不含 DNS 传播与节点重连（另计，见 §5）。

## 2. 前置条件（失联前必须就绪）

1. **备份仓库在异机/异地**：`repo1-path`（pgBackRest）或 `WALG_S3_PREFIX`（WAL-G）
   不与被恢复的 VPS 同一块盘；`pgbackrest check` 与最近一次 `restore-drill.sh` 为 PASS。
2. **离线密钥托管已完成**：Hub WG 私钥与 Vault KEK 已按
   [`backup-secrets.md`](backup-secrets.md) 加密托管在与数据库备份**物理分离**的位置。
3. **热备机已预装**：`agent-hub` 二进制、`/etc/agent-mesh/hub.env` 模板、systemd 单元
   （`deploy/hub-systemd/`）、内核参数（`deploy/hub-systemd/99-agent-mesh.conf`）。
4. **DNS TTL 已压低**：Hub 域名 A 记录 TTL ≤ 60s；备用 IP / DoH 解析器已就绪（§5）。

## 3. 恢复步骤（冷启动到可服务）

以下命令均在**新机**上以 `postgres` / `root` 权限执行。`$STANZA=agent_mesh`。

### 3.1 恢复数据库（二选一）

**pgBackRest：**

```bash
# 1) 初始化数据目录（空目录）
install -d -o postgres -g postgres /var/lib/postgresql/16/main
# 2) 恢复最近一次 full/diff + WAL（restore 会自动写 recovery 配置）
sudo -u postgres pgbackrest --stanza=agent_mesh \
  --pg1-path=/var/lib/postgresql/16/main \
  --delta restore
# 3) 启动 PostgreSQL 并回放到归档末尾
sudo -u postgres pg_ctl -D /var/lib/postgresql/16/main -l /var/log/postgresql/restore.log start
```

**WAL-G：**

```bash
# 1) 载入备份仓库环境（0600，root 所有）
set -a; . /etc/agent-mesh/wal-g.env; set +a
# 2) 拉取最近一次 base backup
sudo -u postgres wal-g backup-fetch /var/lib/postgresql/16/main LATEST
# 3) 写入 recovery 配置（restore_command 指向 WAL-G）
cat >> /var/lib/postgresql/16/main/postgresql.auto.conf <<'EOF'
restore_command = 'wal-g wal-fetch %f %p'
recovery_target_action = 'promote'
EOF
sudo -u postgres touch /var/lib/postgresql/16/main/recovery.signal
sudo -u postgres pg_ctl -D /var/lib/postgresql/16/main -l /var/log/postgresql/restore.log start
```

确认已退出恢复模式：

```bash
psql -U postgres -d agent_mesh -tAc 'SELECT pg_is_in_recovery();'  # 必须为 f
```

### 3.2 重放 WireGuard Peer 与 nftables ACL

`agent-hub` 启动时会自动执行 `wgrelay.ReplayPeers`：从 `devices` 表读取未撤销
（`status <> 'revoked'`）的 `wg_ip` / `wg_public_key`，用 `SyncPeers` 全量写入 `wg0`，
再刷新 `table inet agent_mesh` 规则。**不要在恢复前手工 `wg set`**，以免与启动重放冲突。

需要确认时：

```bash
sudo wg show wg0 peers | wc -l          # 应接近 devices 表中未撤销设备数
sudo nft list table inet agent_mesh     # 规则存在
```

Hub 私钥必须来自离线托管（`/etc/wireguard/wg0.key`，0600，root），**不是**从数据库恢复——
它不在数据库中。详见 [`backup-secrets.md`](backup-secrets.md)。

### 3.3 启动 Hub 并对账

```bash
sudo systemctl daemon-reload
sudo systemctl start agent-hub
# 启动日志应包含 reaper 的 "reaper reconciled stale execution state" 与 stats
journalctl -u agent-hub -n 50 --no-pager
```

`agent-hub serve` 在监听前会同步调用一次 `hub_startup_reconcile(200, 30)`（见
`cmd/agent-hub/main.go` 与 `internal/hub/reaper`）。它收敛：

- 过期执行期限的 sessions / agent_delegations；
- 到期审批（`expired`）与终态会话的审批（`cancelled`）；
- 过期的 `hub_idempotency_keys`；
- 过期分类/记忆队列租约。

手工复核（可选）：

```bash
psql -U postgres -d agent_mesh -c \
  'SELECT * FROM hub_startup_reconcile(200, 30);'
```

### 3.4 验收

```bash
# ConnectRPC 健康探测（公网 443）
curl -fsS https://$HUB_HOST/healthz || true
# 节点在 30s 内应自动重连（DNS 重解析器）
```

## 4. 离线演练（restore-drill.sh）

`deploy/backup/restore-drill.sh` 在**独立 scratch 目录 + 非 5432 端口**上恢复备份，
不允许触碰生产数据目录，也不启动真实 Hub：

```bash
sudo -u postgres deploy/backup/restore-drill.sh \
  --tool pgbackrest --stanza agent_mesh --repo1-path /var/lib/pgbackrest \
  --pgbin /usr/lib/postgresql/16/bin \
  --scratch-dir /var/tmp/agent-mesh-drill --scratch-port 55432 \
  --rto-seconds 300
```

脚本流程：

1. 恢复 base backup + 回放归档 WAL 到 scratch 集群（仅 unix socket，无 TCP）；
2. `goose status`（无 goose 时校验 `goose_db_version >= 8`）；
3. `SELECT * FROM hub_startup_reconcile(200, 30);`
4. 计时，`≤ --rto-seconds` 打印 **PASS**，否则 **FAIL** 并以退出码 1 结束。

脚本内置生产保护：拒绝 root 运行、拒绝 `/var/lib/postgresql/*` 作为 scratch 目录、
拒绝 5432 端口、忽略 `DATABASE_URL`、WAL-G 前缀不含 `drill` 时拒绝执行（除非显式
`--allow-production-repo`）。**每周**用 systemd timer 跑一次并把日志送入告警。

## 5. DNS TTL 缓解

- 恢复后新公网 IP 变化时，递归 DNS 缓存可能让节点继续连旧 IP。缓解：
  1. Hub 域名 TTL 固定 **60s**（提前设置）；
  2. 保留一个**备用 A 记录/弹性 IP**，切流时同时更新；
  3. 节点侧使用系统 DNS 解析器，`agent-node` 在 30 秒内重解析（见架构 hub.md §4）；
  4. 必要时用 DoH/静态 hosts 下发临时新 IP。
- RTO 的 5 分钟**不含**运营商异常 DNS 缓存；若 TTL 已生效，节点应在 30s–60s 内重连。

## 6. 定时演练与告警

```ini
# /etc/systemd/system/agent-mesh-drill.service
[Unit]
Description=Agent Mesh weekly restore drill
After=postgresql.service
[Service]
Type=oneshot
User=postgres
ExecStart=/opt/agent-mesh/deploy/backup/restore-drill.sh \
  --tool pgbackrest --stanza agent_mesh \
  --scratch-dir /var/tmp/agent-mesh-drill \
  --scratch-port 55432 --rto-seconds 300
```

配合 `deploy/observability/prometheus-rules.yaml` 的 `AgentMeshTelemetryAbsent`，
并让 drill 失败通过 `OnFailure=` 触发通知。连续两次 FAIL 视为 DR 就绪度下降，
必须在下一发布前修复。

## 7. 回滚与不可逆操作

- **不要**用 `goose down` 作为数据恢复手段；生产回退用完整备份 + 对账。
- 恢复演练所产生的 scratch 数据在 `--keep-data` 之外会自动清理；不要把 scratch 目录
  指向生产 `PGDATA`。
- 归档/清理 SQL（`sql/maintenance/archive_high_freq.sql`）会物理删除历史行；
  执行前确认保留窗口与备份覆盖范围，遵循该文件头部的保留参数说明。
