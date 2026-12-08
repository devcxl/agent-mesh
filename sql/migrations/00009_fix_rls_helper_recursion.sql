-- ============================================================================
-- 00009: 打破 RLS 助手函数递归（membership helpers → SECURITY DEFINER）
--
-- 缺陷
-- ----
-- 00008 中的 app_can_read_workspace(uuid) / app_can_write_workspace(uuid) /
-- app_is_workspace_admin(uuid) 是 SECURITY INVOKER。它们在函数体内读取
-- `device_workspaces`，而该表的 SELECT 策略 rls_device_workspaces_select 的
-- OR 分支又会回调 app_can_read_workspace(workspace_id)。当调用者（应用角色
-- agent_mesh_app）对目标工作空间没有 device_workspaces 记录、但该工作空间
-- 下存在其他设备的记录时，内层 EXISTS 的过滤条件无法先于 RLS 策略求值，
-- 策略 → 助手 → 策略无限递归，最终以 SQLSTATE 54001
-- "stack depth limit exceeded" 失败。受影响的是所有策略调用这些助手的表
-- （tasks、workspaces、device_workspaces、sessions 等）。
--
-- 修复
-- ----
-- 将三个 membership 助手改为 SECURITY DEFINER，使其内部对
-- workspace_members / device_workspaces 的读取以函数所有者身份执行、绕过
-- RLS（项目所有表均启用 FORCE ROW LEVEL SECURITY，因此所有者必须同时是
-- 超级用户或拥有 BYPASSRLS 才能绕过；见下方部署要求），从根上消除
-- “策略 → 助手 → 同一策略”的递归链路。search_path 仍固定为
-- `public, pg_temp`，函数只返回基于 GUC 与会话成员关系的布尔值，不泄露
-- 行数据，也不执行动态 SQL。
--
-- 部署要求（重要）
-- ----------------
-- 00009 必须在拥有超级用户或 BYPASSRLS 的迁移角色（本项目为 agent_mesh）
-- 下执行，使函数所有者为该角色。若生产环境使用无 BYPASSRLS 的普通角色执行
-- 迁移，FORCE RLS 仍会作用于 SECURITY DEFINER 函数体，递归会重新出现。
-- 应用角色 agent_mesh_app 无 public schema 的 CREATE 权限，无法通过
-- search_path 前置同名函数进行劫持；助手只读取成员关系表并返回 BOOLEAN。
-- ============================================================================

-- +goose Up
-- +goose StatementBegin
DO $$
DECLARE
    fn TEXT;
BEGIN
    FOREACH fn IN ARRAY ARRAY[
        'public.app_can_read_workspace(uuid)',
        'public.app_can_write_workspace(uuid)',
        'public.app_is_workspace_admin(uuid)'
    ]
    LOOP
        EXECUTE format('ALTER FUNCTION %s SECURITY DEFINER', fn);
    END LOOP;
END $$;
-- +goose StatementEnd

-- +goose Down
-- 恢复 00008 的行为：SECURITY INVOKER（函数所有者不变，search_path 保持固定）。
-- +goose StatementBegin
DO $$
DECLARE
    fn TEXT;
BEGIN
    FOREACH fn IN ARRAY ARRAY[
        'public.app_can_read_workspace(uuid)',
        'public.app_can_write_workspace(uuid)',
        'public.app_is_workspace_admin(uuid)'
    ]
    LOOP
        EXECUTE format('ALTER FUNCTION %s SECURITY INVOKER', fn);
    END LOOP;
END $$;
-- +goose StatementEnd
