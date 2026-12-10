-- Assertions for the 00008 -> 00010 upgrade window.
-- run.sh applies up-to 7 first, then upgrades to HEAD and runs this file.
DO $$
DECLARE
    max_version BIGINT;
BEGIN
    SELECT COALESCE(max(version_id), 0) INTO max_version FROM goose_db_version;
    IF max_version < 10 THEN
        RAISE EXCEPTION 'goose_db_version max=% is below 10 after upgrading 00008-00010', max_version;
    END IF;

    -- 00008: auth/RLS hardening columns and tables.
    IF NOT EXISTS (
        SELECT 1 FROM information_schema.columns
        WHERE table_schema = 'public' AND table_name = 'devices' AND column_name = 'owner_user_id'
    ) THEN
        RAISE EXCEPTION '00008 did not add devices.owner_user_id';
    END IF;
    IF NOT EXISTS (
        SELECT 1 FROM information_schema.columns
        WHERE table_schema = 'public' AND table_name = 'workspaces' AND column_name = 'max_concurrent_sessions'
    ) THEN
        RAISE EXCEPTION '00008 did not add workspaces.max_concurrent_sessions';
    END IF;
    IF NOT EXISTS (
        SELECT 1 FROM information_schema.columns
        WHERE table_schema = 'public' AND table_name = 'sessions' AND column_name = 'reserved_budget_usd'
    ) THEN
        RAISE EXCEPTION '00008 did not add sessions.reserved_budget_usd';
    END IF;
    IF to_regclass('public.memory_extraction_runs') IS NULL THEN
        RAISE EXCEPTION '00008 did not create memory_extraction_runs';
    END IF;

    -- 00009: helper functions must be owned by the migration role so
    -- SECURITY DEFINER actually bypasses FORCE RLS.
    IF EXISTS (
        SELECT 1
        FROM pg_proc p
        JOIN pg_roles r ON r.oid = p.proowner
        WHERE p.proname IN ('app_can_read_workspace', 'app_can_write_workspace', 'app_is_workspace_admin')
          AND r.rolname <> current_user
          AND NOT r.rolbypassrls
          AND NOT r.rolsuper
    ) THEN
        RAISE EXCEPTION '00009 RLS helper functions are owned by a role without BYPASSRLS';
    END IF;

    -- 00010: tag dismissals proposed_name column.
    IF NOT EXISTS (
        SELECT 1 FROM information_schema.columns
        WHERE table_schema = 'public' AND table_name = 'task_tag_dismissals' AND column_name = 'proposed_name'
    ) THEN
        RAISE EXCEPTION '00010 did not add task_tag_dismissals.proposed_name';
    END IF;
END $$;
