-- Assertions after 00005 rejected a deliberately cross-board task column.
-- The migration transaction must roll back completely: version stays 4,
-- the dirty row and its legacy data remain untouched, and no 00005 objects leak.
DO $$
DECLARE
    dirty_task UUID := '00000000-0000-4000-8000-00000000000a';
    board_1 UUID := '00000000-0000-4000-8000-000000000002';
    column_2 UUID := '00000000-0000-4000-8000-000000000008';
BEGIN
    IF (SELECT max(version_id) FROM goose_db_version) <> 4 THEN
        RAISE EXCEPTION 'failed 00005 left goose at version %, expected 4',
            (SELECT max(version_id) FROM goose_db_version);
    END IF;

    IF NOT EXISTS (
        SELECT 1 FROM tasks
        WHERE id = dirty_task
          AND board_id = board_1
          AND column_id = column_2
    ) THEN
        RAISE EXCEPTION 'failed 00005 changed or deleted the dirty task instead of rolling back';
    END IF;

    IF EXISTS (
        SELECT 1
        FROM information_schema.columns
        WHERE table_schema = 'public'
          AND table_name = 'tasks'
          AND column_name = 'workspace_id'
    ) THEN
        RAISE EXCEPTION 'failed 00005 left derived tasks.workspace_id behind';
    END IF;

    IF EXISTS (
        SELECT 1 FROM pg_constraint
        WHERE conname = 'fk_tasks_board_column'
          AND conrelid = 'tasks'::regclass
    ) THEN
        RAISE EXCEPTION 'failed 00005 left fk_tasks_board_column behind';
    END IF;

    IF NOT EXISTS (
        SELECT 1 FROM workspaces WHERE name = 'upgrade-v3-fixture'
    ) THEN
        RAISE EXCEPTION 'failed 00005 lost the v3 seed workspace';
    END IF;
END $$;
