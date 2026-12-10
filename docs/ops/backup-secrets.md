# 离线密钥托管：Hub WireGuard 私钥与 Vault KEK

> **一句话总结**：数据库备份只能恢复“上了锁的箱子”，这份文档讲的是怎样把“开箱子的钥匙”单独离线保管，丢了也能按流程找回来。
>
> **读完你会知道**：
> 1. 哪两把钥匙必须脱离数据库单独托管；
> 2. 首次托管、恢复取用、轮换分别怎么做；
> 3. 哪些东西绝对不能和数据库备份放在一起。
>
> **适合谁**：负责 Hub 上线、密钥交接和灾难恢复的运维/安全同学。新手先读[核心概念](../guide/core-concepts.md)与[术语表](../guide/glossary.md)。

**生活类比**：备份像买保险，密钥托管像把保险柜钥匙交给两个不同的人保管——保险柜（数据库备份）里只有加密后的凭证，钥匙（KEK/WG 私钥）不在柜子里。如果钥匙和柜子放在同一个仓库，小偷偷走柜子就等于拿到一切；所以“物理分离”不是形式主义，而是最后一道防线。信封加密（envelope encryption）则是“把钥匙再锁进另一个小盒子”，日常只打开小盒子取数据钥匙。

> 本文只讲**与数据库备份物理分离**的密钥托管。数据库备份（含密文 secrets 行）见
> [`pgbackrest.conf`](../../deploy/backup/pgbackrest.conf) 与
> [`wal-g.env.example`](../../deploy/backup/wal-g.env.example)。
>
> 一句话原则：**数据库备份能恢复“密文”，但不恢复“解开密文的钥匙”**。Hub WG 私钥和
> Vault KEK 必须单独离线加密托管；丢失它们，恢复出来的库也无法解密 secrets，也无法
> 让节点重新接入 WireGuard。

## 1. 需要单独托管的两类密钥

| 密钥 | 位置（运行态） | 丢失后果 | 是否在数据库中 |
|---|---|---|---|
| Hub WireGuard 私钥 | `/etc/wireguard/wg0.key`（0600 = 仅文件所有者可读写，root 所有） | 所有节点无法完成 WG 握手，mesh 不可用 | **否**（只有公钥分发给节点） |
| Vault KEK（Key Encryption Key，用来加密/解密数据密钥的主密钥） | `AGENT_MESH_VAULT_KEK`（32 字节 AES-256，hex/base64） | 无法解密 `secrets` 表内所有密文 | **否**（只存密文与 key_version） |
| （可选）KEK 旧版本 | `AGENT_MESH_VAULT_KEK_PREVIOUS` | 轮换窗口内旧密文无法解密 | 否 |

实现参考：`internal/hub/vault/crypto.go`（`EnvVaultKEK` / `EnvVaultKEKPrevious`，
`KEKSize=32`）。**Hub 进程不读取 `wg0.key`**：接口与私钥由宿主机 `wg-quick` 创建并持有，
`wgrelay` 只通过 `wg`/UAPI 增删 Peer；`devices.wg_public_key` 存的是**节点**公钥，不是 Hub 私钥。

## 2. 托管介质与分离要求

1. **物理分离**：密钥托管介质不得与数据库备份仓库（S3 bucket / pgBackRest 盘；pgBackRest 是 PostgreSQL 备份工具）同账户、
   同地域、同管理员路径。理想情况是离线硬件（YubiKey / 加密 U 盘）或独立密码库。
2. **信封加密**：用 age / GPG（两种常用的文件加密工具；或 Vault 自身的 seal 机制）对密钥文件加密，
   收件人只保留离线私钥；明文 KEK 只允许在 Hub 进程内存中出现。
3. **双人控制**：至少两份副本、两个保管人；任一份丢失仍可恢复，任一人无法单独还原。
4. **审计**：每次取用记录时间、人员、用途；定期轮换并复核。

推荐目录（离线介质内）：

```
agent-mesh-secrets/
  README.md                  # 本流程摘要 + 取用联系人
  wg0.key.age                # age 加密的 Hub WireGuard 私钥
  vault-kek.age              # age 加密的主 KEK（含 key_version）
  vault-kek-previous.age     # 可选：轮换期旧 KEK
  checksums.sha256           # 上述文件的 SHA-256
  escrow-recipients.txt      # 收件人公钥/指纹（不含私钥）
```

## 3. 创建与加密（首次托管）

在**可信离线机**上执行，明文不落盘到共享存储：

```bash
# Hub WG 私钥：从 Hub 上导出后立即加密（不要经 shell 历史）
age -r "$ESCROW_PUBKEY" -o wg0.key.age < /etc/wireguard/wg0.key
shred -u /tmp/wg0.key 2>/dev/null || true

# Vault KEK：生成 32 字节随机值并加密；同时记录 key_version（默认 v1）
head -c 32 /dev/urandom | base64 > /tmp/vault-kek.b64
age -r "$ESCROW_PUBKEY" -o vault-kek.age /tmp/vault-kek.b64
shred -u /tmp/vault-kek.b64

sha256sum wg0.key.age vault-kek.age > checksums.sha256
```

- KEK 生成后**先在 Hub 上配置并验证**一次 secret 的加密/解密往返，再把离线副本封存。
- `key_version` 与 `AGENT_MESH_VAULT_KEK_VERSION` 必须一致，否则旧密文无法解密。
- 部署时只通过 systemd `EnvironmentFile`（或容器 env）注入 `AGENT_MESH_VAULT_KEK` 系列变量；不要把 KEK 写进 `hub.env` 的版本库副本、日志或工单。

## 4. 恢复取用流程

1. 从离线介质取出 `vault-kek.age` / `wg0.key.age`，在**新机本地**解密到 0600 临时文件；
2. 写入运行态位置：
   ```bash
   install -m 0600 -o root -g root wg0.key /etc/wireguard/wg0.key
   # KEK 写入 root-only 的 EnvironmentFile（KEY=VALUE），不写进命令行、不落地为裸文件
   install -m 0600 -o root -g root hub.env /etc/agent-mesh/hub.env
   ```
3. `hub.env` 只存放环境变量（不引用裸密钥文件）：
   ```ini
   # Service 单元使用 EnvironmentFile=/etc/agent-mesh/hub.env；
   # 真实值只写进 root-only (0600) 的 hub.env。
   AGENT_MESH_VAULT_KEK=<32 字节 AES-256，hex/base64>
   AGENT_MESH_VAULT_KEK_PREVIOUS=<轮换期旧 KEK，可选>
   AGENT_MESH_VAULT_KEK_VERSION=<主 KEK 版本，默认 v1>
   AGENT_MESH_HUB_WG_PUBLIC_KEY=<公钥，可公开>
   ```
   Vault 只从环境变量读取（`AGENT_MESH_VAULT_KEK` / `_PREVIOUS` / `_VERSION`）；systemd 用 `EnvironmentFile` 或容器 env 注入，不要写进命令行或版本库。写入后 `shred -u` 第 1 步解出的临时明文。
4. 启动后验证：`ListSecretsMetadata` 能返回元数据、`CreateSecret`→解密往返成功；
   `wg show wg0` 有 peer 且节点握手成功。
5. 取用记录归档；临时明文 `shred -u`。

## 5. 轮换

- **WG 私钥轮换**：生成新私钥 → 更新 Hub → 通过 `agent-hub` 下发新 `hub_public_key`
  给节点（`JoinMesh` 响应字段）→ 旧 peer 逐步失效 → 旧私钥归档后销毁。
- **Vault KEK 轮换**：新 KEK 设为 primary、旧 KEK 设为
  `AGENT_MESH_VAULT_KEK_PREVIOUS`，在线重加密所有 `secrets` 后移除旧 KEK；
  轮换完成后重新生成离线 `vault-kek.age` 并销毁旧介质副本。
- 轮换期间两份 KEK 都必须能解密，直到确认无旧 `key_version` 记录残留。

## 6. 明确分离的边界

- **数据库备份**（pgBackRest / WAL-G 两种 PostgreSQL 备份工具）包含 `secrets.ciphertext` 与 `key_version`，
  但**不包含** KEK 明文；把 KEK 放进备份仓库等于抵消信封加密。
- **对象存储附件**（S3/R2/MinIO）是独立数据面；恢复数据库后按需同步对象，
  不与密钥托管混放。
- **JWT 签名密钥**与 **storage signing secret** 同样不属于数据库备份，应按同一套离线
  托管流程管理（本文件聚焦 KEK 与 WG 私钥，其余密钥沿用相同介质与分离要求）。
- 任何 `*.env` 模板（[`wal-g.env.example`](../../deploy/backup/wal-g.env.example)）只含
  占位符，真实值一律来自密码库 / 离线介质，禁止提交仓库。

## 7. 常见错误

- **把 KEK 放进备份仓库或版本库**：这等于把钥匙和保险柜放在一起，信封加密形同虚设。
- **只备份 SQL dump**：密文能恢复，但没有 KEK 解不开；附件本体也不在 dump 里。
- **明文经过 shell 历史或临时盘**：导出私钥/KEK 时用管道直接加密，结束后 `shred -u`，不要留下明文文件。
- **轮换后立刻销毁旧 KEK**：必须确认没有旧 `key_version` 的密文残留，否则旧数据永远解不开。
- **把 `hub.env` 提交进仓库**：模板只放占位符，真实值只写进 root-only 的运行时文件。

## 8. 演练检查单

- [ ] 离线介质可读、`checksums.sha256` 校验通过；
- [ ] 在 scratch 恢复的库上能用取出的 KEK 解密一条既有 secret（不透出明文）；
- [ ] `wg0.key` 能让 `wg show wg0` 正常握手；
- [ ] 双人保管人均确认可独立完成恢复；
- [ ] 演练记录与取用审计已归档。

**怎么确认成功**：以上全部勾选才算通过；任一项失败都视为密钥托管未就绪，不能把“数据库能启动”当成恢复成功。
