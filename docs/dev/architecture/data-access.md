# 数据访问约定

> **一句话总结**：读查询优先写进 `sql/queries/*.sql` 交给 sqlc 生成；只有 sqlc 表达不了的 SQL 才写在服务的 `store_pgx.go` 里，并且两种方式都必须走 `db.Scope` 事务。

## 选择标准

| 场景 | 放在哪里 | 写法 |
|---|---|---|
| 固定 SQL 的单表/简单连接读写、分页查询、批量更新 | `sql/queries/<domain>.sql` | `-- name: QueryName :one\|:many\|:exec`，执行 `sqlc generate` 更新 `internal/db` |
| 动态过滤条件、`FOR UPDATE` / advisory lock、多步 CTE、依赖运行时拼接的排序或 upsert | 服务的 `store_pgx.go` | 手写 `tx.QueryRow` / `tx.Query` / `tx.Exec`，参数化占位符，禁止拼接用户输入 |
| 迁移、回填、RLS 策略、数据库函数 | `sql/migrations/` | goose 迁移，不在 Go 代码里补表结构 |

判断顺序：先看 `sql/queries` 是否已有可复用的查询；没有就先尝试 sqlc（大多数 CRUD 与游标分页都能生成）；只有在类型/事务控制明显更差时才落到 `store_pgx.go`，并在函数上方用一句话说明原因。

## 必须遵守的边界

1. **所有业务查询都在 `db.WithScopeTx` / `db.WithScopeReadOnlyTx` 事务内执行**，通过 `db.New(tx)` 取 `*db.Queries` 或直接使用 `pgx.Tx`。不要用连接池直接查询业务表，否则会绕过 `SET LOCAL app.current_*` 与 RLS。
2. 只有显式的系统任务（启动对账、后台巡检、跨工作空间维护）使用 `db.WithSystemTx`，并且集中在 `reaper`、启动迁移或明确命名的系统方法里。
3. 服务分层保持固定：
   - `service.go` / `handler.go`：参数校验、权限与作用域解析、事务编排、事件发布；
   - `store_pgx.go`：SQL 与行扫描；
   - `mapping.go` / `validate.go`：proto 与领域类型互转、输入校验。
4. 跨服务重复的 RPC 小工具（UUID 解析、分页令牌、哈希、错误映射）统一放在 `internal/hub/connectx`，不要在各服务里各写一份。
5. 幂等写入统一走 `internal/hub/idempotency`（键长度校验、TTL、事务内完成记录）；不要在服务里自定义幂等表或键长上限。

## 测试夹具

- 需要真实 PostgreSQL 的测试调用 `db.OpenTestPools(t)`（`DATABASE_URL` 未设置时自动 skip），得到 `sysPool`（建夹具）与 `appPool`（`NOBYPASSRLS`，验证 RLS）。
- 需要完整进程内 Hub（HTTP/ConnectRPC/SSE）的测试使用 `internal/testhub.New(t, opts)`，不要在每个包内重新拼装服务图。
- 包级集成测试可以在本包 `*_test.go` 中保留只读断言辅助函数，但建库、建角色、启服务这类公共步骤不要复制。
