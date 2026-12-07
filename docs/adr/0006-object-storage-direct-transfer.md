# ADR-0006: 大文件走对象存储预签名直传，不经 Hub 中继

- 状态：已采纳
- 日期：2026-12-03
- 关联：[Hub 设计](../architecture/hub.md)、[数据库设计](../database/schema.md)

## 背景

星型 WireGuard 中继意味着所有跨设备流量都要经过公网 Hub。评审指出：附件、超长工具日志（`cat`/测试输出可达数 MB）、Checkpoint Diff、跨机 Git Patch 若都走隧道：

- Hub 带宽「进一次、出一次」翻倍消耗，按流量计费的 VPS 成本不可控；
- 大文件传输挤占低延迟 RPC 与流式 Token 的带宽；
- Hub 进程内存中转大文件会引入 GC 抖动。

## 决策

**数据面旁路**：

- `attachments` 元数据入库，内容存对象存储（S3 / Cloudflare R2 / MinIO，开发环境可用 `storage_backend = 'local'`）；
- Hub 的 `storage` 模块只签发**短时效 Presigned PUT/GET URL**，不中转文件内容；
- 按 `sha256` 内容寻址去重，多端上传同一文件只存一份；
- `expires_at` 到期由 Hub 定期回收临时产物（`tool_output`、`checkpoint_diff`）；
- 工具输出超过 32KB 自动溢出为附件，模型上下文只保留头尾摘要与 `attachment_id`。

## 后果

**正向**

- Hub 带宽只承载控制信令、流式 Token 与内网 RPC，成本与延迟可控；
- 大文件传输直连对象存储，速度取决于端侧与存储商之间的链路；
- 内容去重节省存储与传输。

**代价**

- 节点必须能访问对象存储公网端点（或配置内网 S3/MinIO）；
- 预签名 URL 需严格控制 TTL 与最小权限（单对象、单方法）；
- 多存储后端（S3/R2/MinIO）需要统一适配层（`aws-sdk-go-v2/service/s3` 已覆盖）。

## 备选方案

| 方案 | 否决原因 |
|---|---|
| Hub 直接中转文件 | 双倍带宽、内存与 GC 压力、成本不可控 |
| 附件全存数据库 `BYTEA` | 膨胀 WAL 与备份体积，拖垮数据库 |
| 节点间直连传输 | 与 ADR-0001 的星型拓扑冲突，回到 NAT 问题 |

## 状态变更 / 补充（2026-12-08）

由 [ADR-0014](0014-composite-fk-and-rls-isolation.md) 与 `sql/migrations/00008_auth_rls_delegation_hardening.sql` 扩展：

- 去重边界收紧为**工作空间内去重**（`workspaces/<workspace_id>/blobs/<sha256>`）；
- 新增 `storage_objects` 维护 `ref_count` 与 `gc_status`（`active`/`pending_delete`/`deleted`），防过期临时附件 GC 误删共享对象；
- `attachments` 新增 `upload_status` 上传确认状态机与 `'git_bundle'` 类型。
