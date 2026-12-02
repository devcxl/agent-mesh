-- Assertions after a 65-character label made 00003 fail (disposable upgrade DB only).
DO $$
DECLARE
    fixture_workspace UUID := '00000000-0000-4000-8000-000000000001';
    fixture_task UUID := '00000000-0000-4000-8000-000000000004';
    expected_label TEXT := repeat('y', 65);
BEGIN
    IF (SELECT max(version_id) FROM goose_db_version) <> 2 THEN
        RAISE EXCEPTION 'failed 00003 left goose at version %, expected 2',
            (SELECT max(version_id) FROM goose_db_version);
    END IF;

    IF to_regclass('public.task_tags') IS NOT NULL
       OR to_regclass('public.task_tag_links') IS NOT NULL THEN
        RAISE EXCEPTION 'failed 00003 left tag tables behind; migration was not atomic';
    END IF;

    IF NOT EXISTS (
        SELECT 1
        FROM information_schema.columns
        WHERE table_schema = 'public'
          AND table_name = 'tasks'
          AND column_name = 'labels'
    ) THEN
        RAISE EXCEPTION 'failed 00003 removed tasks.labels instead of rolling back';
    END IF;

    IF (SELECT cardinality(labels) FROM tasks WHERE id = fixture_task) <> 1 THEN
        RAISE EXCEPTION 'failed 00003 changed the legacy labels array';
    END IF;

    IF (SELECT labels[1] FROM tasks WHERE id = fixture_task) IS DISTINCT FROM expected_label THEN
        RAISE EXCEPTION 'overlong label was truncated or lost instead of failing intact';
    END IF;

    IF (SELECT char_length(labels[1]) FROM tasks WHERE id = fixture_task) <> 65 THEN
        RAISE EXCEPTION 'overlong label length changed';
    END IF;

    IF EXISTS (
        SELECT 1
        FROM tasks t
        JOIN task_boards b ON b.id = t.board_id
        WHERE b.workspace_id = fixture_workspace
          AND t.id = fixture_task
          AND t.labels IS NULL
    ) THEN
        RAISE EXCEPTION 'labels array became NULL after failed migration';
    END IF;
END $$;
