-- Assertions after `goose down-to 2` restored the 00002 label contract.
-- Disposable upgrade DB only. Down keeps the label set, not the original array order.
DO $$
DECLARE
    task_with_duplicates UUID := '00000000-0000-4000-8000-000000000004';
    task_with_boundary_label UUID := '00000000-0000-4000-8000-000000000005';
BEGIN
    IF (SELECT max(version_id) FROM goose_db_version) <> 2 THEN
        RAISE EXCEPTION 'expected goose version 2 after down, got %',
            (SELECT max(version_id) FROM goose_db_version);
    END IF;

    IF NOT EXISTS (
        SELECT 1
        FROM information_schema.columns
        WHERE table_schema = 'public'
          AND table_name = 'tasks'
          AND column_name = 'labels'
    ) THEN
        RAISE EXCEPTION '00003 down did not restore tasks.labels';
    END IF;

    IF to_regclass('public.task_tags') IS NOT NULL
       OR to_regclass('public.task_tag_links') IS NOT NULL
       OR to_regclass('public.tag_classification_runs') IS NOT NULL
       OR to_regclass('public.tag_classification_policies') IS NOT NULL THEN
        RAISE EXCEPTION '00003 down left tag tables behind';
    END IF;

    IF EXISTS (
        SELECT 1
        FROM information_schema.columns
        WHERE table_schema = 'public'
          AND table_name = 'tools'
          AND column_name IN ('execution_target', 'builtin_key')
    ) THEN
        RAISE EXCEPTION '00003 down left tools columns behind';
    END IF;

    IF (SELECT cardinality(labels) FROM tasks WHERE id = task_with_duplicates) <> 3 THEN
        RAISE EXCEPTION '00003 down did not restore the three distinct labels for task %',
            task_with_duplicates;
    END IF;

    IF NOT (SELECT labels @> ARRAY['backend', 'frontend', 'P0'] FROM tasks WHERE id = task_with_duplicates) THEN
        RAISE EXCEPTION '00003 down lost labels for task %', task_with_duplicates;
    END IF;

    IF (SELECT cardinality(labels) FROM tasks WHERE id = task_with_boundary_label) <> 3 THEN
        RAISE EXCEPTION '00003 down did not restore the three distinct labels for task %',
            task_with_boundary_label;
    END IF;

    IF NOT (SELECT labels @> ARRAY['backend', '前端 UI', repeat('x', 64)] FROM tasks WHERE id = task_with_boundary_label) THEN
        RAISE EXCEPTION '00003 down lost or truncated labels for task %', task_with_boundary_label;
    END IF;
END $$;
