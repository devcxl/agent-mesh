-- Assertions for the 00003 lossless label backfill (disposable upgrade DB only).
DO $$
DECLARE
    fixture_workspace UUID := '00000000-0000-4000-8000-000000000001';
    fixture_workspace_2 UUID := '00000000-0000-4000-8000-000000000006';
    task_with_duplicates UUID := '00000000-0000-4000-8000-000000000004';
    task_with_boundary_label UUID := '00000000-0000-4000-8000-000000000005';
BEGIN
    IF EXISTS (
        SELECT 1
        FROM information_schema.columns
        WHERE table_schema = 'public'
          AND table_name = 'tasks'
          AND column_name = 'labels'
    ) THEN
        RAISE EXCEPTION 'tasks.labels still exists after 00003';
    END IF;

    IF (SELECT count(*) FROM task_tags WHERE workspace_id = fixture_workspace) <> 5 THEN
        RAISE EXCEPTION 'expected 5 backfilled tags, got %',
            (SELECT count(*) FROM task_tags WHERE workspace_id = fixture_workspace);
    END IF;

    IF NOT EXISTS (SELECT 1 FROM task_tags WHERE workspace_id = fixture_workspace AND name = 'backend')
       OR NOT EXISTS (SELECT 1 FROM task_tags WHERE workspace_id = fixture_workspace AND name = 'frontend')
       OR NOT EXISTS (SELECT 1 FROM task_tags WHERE workspace_id = fixture_workspace AND name = 'P0')
       OR NOT EXISTS (SELECT 1 FROM task_tags WHERE workspace_id = fixture_workspace AND name = '前端 UI') THEN
        RAISE EXCEPTION 'backfilled tag names do not match the legacy labels';
    END IF;

    IF NOT EXISTS (
        SELECT 1
        FROM task_tags
        WHERE workspace_id = fixture_workspace
          AND name = repeat('x', 64)
          AND char_length(name) = 64
    ) THEN
        RAISE EXCEPTION '64-character boundary label was not preserved exactly';
    END IF;

    IF (SELECT count(*) FROM task_tags WHERE workspace_id = fixture_workspace_2) <> 1 THEN
        RAISE EXCEPTION 'second workspace should have its own single backfilled tag, got %',
            (SELECT count(*) FROM task_tags WHERE workspace_id = fixture_workspace_2);
    END IF;

    IF NOT EXISTS (
        SELECT 1 FROM task_tags WHERE workspace_id = fixture_workspace_2 AND name = 'backend'
    ) THEN
        RAISE EXCEPTION 'same-named tag was not scoped to the second workspace';
    END IF;

    IF (SELECT count(*)
        FROM task_tag_links l
        JOIN tasks t ON t.id = l.task_id
        JOIN task_boards b ON b.id = t.board_id
        WHERE b.workspace_id = fixture_workspace_2) <> 1 THEN
        RAISE EXCEPTION 'second workspace should have exactly one backfilled link';
    END IF;

    IF (SELECT count(*)
        FROM task_tag_links l
        JOIN tasks t ON t.id = l.task_id
        JOIN task_boards b ON b.id = t.board_id
        WHERE b.workspace_id = fixture_workspace) <> 6 THEN
        RAISE EXCEPTION 'expected 6 task_tag_links rows, got %',
            (SELECT count(*)
             FROM task_tag_links l
             JOIN tasks t ON t.id = l.task_id
             JOIN task_boards b ON b.id = t.board_id
             WHERE b.workspace_id = fixture_workspace);
    END IF;

    IF (SELECT count(*)
        FROM task_tag_links l
        WHERE l.task_id = task_with_duplicates) <> 3 THEN
        RAISE EXCEPTION 'duplicate labels were not deduplicated for task %', task_with_duplicates;
    END IF;

    IF (SELECT count(*)
        FROM task_tag_links l
        WHERE l.task_id = task_with_boundary_label) <> 3 THEN
        RAISE EXCEPTION 'task % should have three distinct tags', task_with_boundary_label;
    END IF;

    IF EXISTS (
        SELECT 1
        FROM task_tag_links l
        JOIN tasks t ON t.id = l.task_id
        JOIN task_boards b ON b.id = t.board_id
        WHERE b.workspace_id = fixture_workspace
          AND (l.source <> 'user'
               OR l.reason IS DISTINCT FROM 'backfilled from tasks.labels by migration 00003')
    ) THEN
        RAISE EXCEPTION 'backfilled links must record source=user and the migration reason';
    END IF;

    IF EXISTS (
        SELECT 1
        FROM task_tag_links l
        JOIN tasks t ON t.id = l.task_id
        JOIN task_boards b ON b.id = t.board_id
        JOIN task_tags g ON g.id = l.tag_id
        WHERE g.workspace_id <> b.workspace_id
    ) THEN
        RAISE EXCEPTION 'task_tag_links crossed workspace boundaries during backfill';
    END IF;
END $$;
