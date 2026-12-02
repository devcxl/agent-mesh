-- Run after goose up on the same disposable DB as upgrade_v3_seed.sql.
DO $$
BEGIN
    IF (SELECT count(*)
        FROM workspaces w
        JOIN task_boards b ON b.workspace_id = w.id
        JOIN tasks t ON t.board_id = b.id
        JOIN task_columns c ON c.id = t.column_id AND c.board_id = b.id
        JOIN task_tag_links l ON l.task_id = t.id
        JOIN task_tags g ON g.id = l.tag_id AND g.workspace_id = w.id
        JOIN tag_classification_runs r ON r.id = l.classifier_run_id AND r.task_id = t.id
        JOIN tag_classification_policies p ON p.id = r.policy_id AND p.workspace_id = w.id
        JOIN sessions s ON s.task_id = t.id AND s.workspace_id = w.id
        JOIN messages m ON m.id = s.compacted_up_to_message_id AND m.session_id = s.id
        JOIN message_blocks mb ON mb.message_id = m.id
        JOIN tool_approvals a ON a.message_block_id = mb.id AND a.session_id = s.id
        WHERE w.name = 'upgrade-v3-fixture' AND g.name = 'v3' AND l.source = 'classifier'
          AND r.status = 'succeeded' AND s.status = 'completed' AND a.status = 'expired'
          AND m.cost_usd = 0.012300 AND s.spent_usd = m.cost_usd) <> 1
    THEN
        RAISE EXCEPTION '00003 fixture lost its scope, history, or settlement during upgrade';
    END IF;
    IF (SELECT count(*) = 2 AND count(*) FILTER (WHERE r.status = 'running') = 0
             AND count(*) FILTER (WHERE r.status = 'queued') <= 1
        FROM workspaces w
        JOIN tag_classification_policies p ON p.workspace_id = w.id
        JOIN tag_classification_runs r ON r.policy_id = p.id
        WHERE w.name = 'upgrade-v3-fixture' AND r.input_hash = repeat('b', 64)) IS NOT TRUE
    THEN
        RAISE EXCEPTION 'legacy duplicate classification rows were lost or left active twice';
    END IF;
END $$;
