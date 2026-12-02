# ADR-0007: 流式输出内存聚合 + 500ms~1s 节流落盘

- 状态：已采纳
- 日期：2026-12-03
- 关联：[Hub 设计](../architecture/hub.md)、[运行时链路](../architecture/runtime-flows.md)

## 背景

LLM 流式输出每秒可产生数十个 Chunk。若按 Token/Chunk 频率逐条 `UPDATE message_blocks`：

- PostgreSQL 会迅速被 WAL 写入打爆，影响同库其他事务；
- 每次 UPDATE 都伴随行锁与索引维护，吞吐随并发会话线性恶化；
- 客户端流式体验也会被数据库抖动拖慢。

## 决策

**推送与落盘解耦**：

- `gateway` 在内存中按 `(message_id, seq_index)` 聚合 Block 内容；
- 每 500ms~1s 批量落盘一次（UPSERT）；
- 仅在以下时点强制刷盘：
  - Block 结束（`tool_use` / `tool_result` 完成）；
  - 会话状态切换（`streaming → completed / failed / aborted`）；
  - 异常中断或节点断连；
- 客户端实时流直接从内存扇出，不等待数据库写入。

## 后果

**正向**

- 数据库写入量下降 1~2 个数量级；
- 流式体验与持久化解耦，互不拖累；
- 崩溃最多丢失约 1 秒的流式增量，可在重连后标记 `failed`/`aborted` 并以最后一次落盘内容为准。

**代价**

- Hub 需要在内存中维护活跃 Block 缓冲，需设置会话并发上限与背压；
- 需实现幂等 UPSERT 与「最后写入者」语义；
- 多 Hub 实例部署时（未来水平扩展）需要把缓冲迁移到共享层或做会话粘性路由。
