-- tests/db/check_queue.sql — integration assertions for 00007.
-- Run on a disposable DB after all migrations:
--   psql -v ON_ERROR_STOP=1 -f tests/db/check_queue.sql
-- One transaction, all fixtures rolled back. Two-session SKIP LOCKED behavior
-- still needs a Hub worker integration test.
BEGIN;

DO $check_queue$
DECLARE
    v_ws UUID; v_board UUID; v_col UUID;
    v_task1 UUID; v_task2 UUID; v_task3 UUID; v_task4 UUID;
    v_tag1 UUID; v_tag2 UUID; v_policy UUID;
    v_hash TEXT; v_hash2 TEXT; v_now TEXT; v_snapshot JSONB;
    v_run UUID; v_run2 UUID; v_run3 UUID;
    v_claim UUID; v_token UUID; v_token2 UUID; v_token3 UUID;
    v_attempt INTEGER; v_expires TIMESTAMPTZ;
    v_status TEXT; v_completed BOOLEAN; v_applied UUID[];
    v_event UUID; v_payload JSONB; v_count INTEGER;
    v_suggestions JSONB;
BEGIN
    -- 0. Schema contract
    IF (SELECT count(*) FROM information_schema.columns
        WHERE table_schema='public' AND table_name='tag_classification_runs'
          AND column_name IN ('input_snapshot','input_hash_version','attempt_count',
              'max_attempts','claim_token','claimed_by','claimed_at',
              'claim_expires_at','error_code')) <> 9 THEN
        RAISE EXCEPTION '00007 queue columns are incomplete';
    END IF;
    IF (SELECT column_default FROM information_schema.columns
        WHERE table_schema='public' AND table_name='tag_classification_runs'
          AND column_name='input_hash_version') <> '1' THEN
        RAISE EXCEPTION 'input_hash_version must default to 1 for new rows';
    END IF;
    IF to_regclass('public.uq_tag_classification_runs_v1_input') IS NULL
       OR to_regclass('public.idx_tag_classification_runs_claim_expiry') IS NULL THEN
        RAISE EXCEPTION '00007 indexes are missing';
    END IF;
    IF NOT EXISTS (SELECT 1 FROM pg_constraint WHERE conname='chk_tag_classification_runs_claim_state')
       OR NOT EXISTS (SELECT 1 FROM pg_constraint WHERE conname='chk_tag_classification_runs_attempts')
       OR NOT EXISTS (SELECT 1 FROM pg_constraint WHERE conname='chk_tag_classification_runs_terminal_finished') THEN
        RAISE EXCEPTION '00007 constraints are missing';
    END IF;
    IF to_regprocedure('tag_classification_input_snapshot(uuid,uuid)') IS NULL
       OR to_regprocedure('tag_classification_input_hash(uuid,uuid)') IS NULL
       OR to_regprocedure('enqueue_tag_classification_run(uuid,text,integer)') IS NULL
       OR to_regprocedure('reap_tag_classification_claims(integer)') IS NULL
       OR to_regprocedure('claim_tag_classification_runs(text,integer,integer)') IS NULL
       OR to_regprocedure('fail_tag_classification_run(uuid,uuid,text,text,boolean)') IS NULL
       OR to_regprocedure('complete_tag_classification_run(uuid,uuid,jsonb,uuid[],uuid,integer,jsonb)') IS NULL THEN
        RAISE EXCEPTION '00007 functions are missing';
    END IF;
    IF EXISTS (SELECT 1 FROM tag_classification_runs WHERE status='running' AND claim_token IS NULL) THEN
        RAISE EXCEPTION 'running rows must carry claim state';
    END IF;

    -- 1. Fixtures
    INSERT INTO workspaces(name) VALUES ('check-queue-'||substr(gen_random_uuid()::text,1,10)) RETURNING id INTO v_ws;
    INSERT INTO task_boards(workspace_id,name) VALUES (v_ws,'Queue Board') RETURNING id INTO v_board;
    INSERT INTO task_columns(board_id,name,category,position,is_default)
        VALUES (v_board,'Queue Column','ready',1,true) RETURNING id INTO v_col;
    INSERT INTO tasks(board_id,column_id,title,description,priority,position)
        VALUES (v_board,v_col,'Queue task one','desc one','P2',1) RETURNING id INTO v_task1;
    INSERT INTO tasks(board_id,column_id,title,description,priority,position)
        VALUES (v_board,v_col,'Queue task two','desc two','P2',2) RETURNING id INTO v_task2;
    INSERT INTO tasks(board_id,column_id,title,description,priority,position)
        VALUES (v_board,v_col,'Queue task three','desc three','P2',3) RETURNING id INTO v_task3;
    INSERT INTO tasks(board_id,column_id,title,description,priority,position)
        VALUES (v_board,v_col,'Queue task four','desc four','P2',4) RETURNING id INTO v_task4;
    INSERT INTO task_tags(workspace_id,name,description) VALUES (v_ws,'alpha','Alpha tag') RETURNING id INTO v_tag1;
    INSERT INTO task_tags(workspace_id,name,description) VALUES (v_ws,'beta','Beta tag') RETURNING id INTO v_tag2;
    INSERT INTO tag_classification_policies(
        workspace_id,classifier_kind,strategy,trigger_events,min_confidence,max_tags,auto_apply,allow_new_tag_suggestions)
        VALUES (v_ws,'llm_structured','json_multi_label',ARRAY['task.updated'],0.600,3,true,false)
        RETURNING id INTO v_policy;
    INSERT INTO task_tag_links(task_id,tag_id,workspace_id,source,reason)
        VALUES (v_task1,v_tag1,v_ws,'user','fixture user link');

    -- 2. Hash v1: content + policy hash + vocabulary hash, no raw policy metadata
    v_snapshot := tag_classification_input_snapshot(v_task1,v_policy);
    IF v_snapshot IS NULL OR v_snapshot->>'schema' <> 'tag-classification-input.v1' THEN
        RAISE EXCEPTION 'input snapshot schema mismatch';
    END IF;
    IF NOT ((v_snapshot->'policy') ? 'hash')
       OR ((v_snapshot->'policy') ? 'prompt_template')
       OR ((v_snapshot->'policy') ? 'metadata') THEN
        RAISE EXCEPTION 'policy must be represented by a hash without raw prompt/metadata';
    END IF;
    IF jsonb_array_length(v_snapshot->'vocabulary') IS NOT NULL THEN
        RAISE EXCEPTION 'vocabulary must be stored as a hash, not a raw array';
    END IF;
    v_hash := tag_classification_input_hash(v_task1,v_policy);
    IF v_hash !~ '^[0-9a-f]{64}$' THEN RAISE EXCEPTION 'input_hash is not SHA-256 hex'; END IF;
    IF v_hash <> encode(sha256(convert_to(v_snapshot::text,'UTF8')),'hex') THEN
        RAISE EXCEPTION 'input_hash does not hash the snapshot';
    END IF;
    IF tag_classification_input_hash(v_task1,v_policy) <> v_hash THEN
        RAISE EXCEPTION 'input_hash is not deterministic';
    END IF;

    UPDATE tasks SET title='edited',description='edited',priority='P1' WHERE id=v_task1;
    IF tag_classification_input_hash(v_task1,v_policy) = v_hash THEN
        RAISE EXCEPTION 'task content did not change input_hash';
    END IF;
    UPDATE tasks SET title='Queue task one',description='desc one',priority='P2' WHERE id=v_task1;

    UPDATE task_columns SET name='edited column' WHERE id=v_col;
    IF tag_classification_input_hash(v_task1,v_policy) = v_hash THEN
        RAISE EXCEPTION 'column semantics did not change input_hash';
    END IF;
    UPDATE task_columns SET name='Queue Column' WHERE id=v_col;

    UPDATE tag_classification_policies SET min_confidence=0.700 WHERE id=v_policy;
    IF tag_classification_input_hash(v_task1,v_policy) = v_hash THEN
        RAISE EXCEPTION 'policy config did not change input_hash';
    END IF;
    UPDATE tag_classification_policies SET min_confidence=0.600 WHERE id=v_policy;

    UPDATE task_tags SET description='edited tag' WHERE id=v_tag1;
    IF tag_classification_input_hash(v_task1,v_policy) = v_hash THEN
        RAISE EXCEPTION 'vocabulary description did not change input_hash';
    END IF;
    UPDATE task_tags SET description='Alpha tag' WHERE id=v_tag1;

    UPDATE tag_classification_policies SET updated_at=now() WHERE id=v_policy;
    UPDATE tasks SET position=position+1 WHERE id=v_task1;
    UPDATE task_tag_links SET reason='edited user link' WHERE task_id=v_task1;
    IF tag_classification_input_hash(v_task1,v_policy) <> v_hash THEN
        RAISE EXCEPTION 'timestamp/position/tag-link changes must not change v1 hash';
    END IF;

    -- 3. Enqueue gating and permanent idempotency
    IF enqueue_tag_classification_run(v_task1,'task.created',3) IS NOT NULL THEN
        RAISE EXCEPTION 'event outside trigger_events was enqueued';
    END IF;
    UPDATE tag_classification_policies SET is_enabled=false WHERE id=v_policy;
    IF enqueue_tag_classification_run(v_task1,'task.updated',3) IS NOT NULL THEN
        RAISE EXCEPTION 'disabled policy was enqueued';
    END IF;
    UPDATE tag_classification_policies SET is_enabled=true WHERE id=v_policy;
    UPDATE tasks SET archived_at=now() WHERE id=v_task1;
    IF enqueue_tag_classification_run(v_task1,'task.updated',3) IS NOT NULL THEN
        RAISE EXCEPTION 'archived task was enqueued';
    END IF;
    UPDATE tasks SET archived_at=NULL WHERE id=v_task1;

    v_run := enqueue_tag_classification_run(v_task1,'task.updated',3);
    IF v_run IS NULL OR enqueue_tag_classification_run(v_task1,'task.updated',3) <> v_run THEN
        RAISE EXCEPTION 'enqueue is not idempotent';
    END IF;
    IF (SELECT count(*) FROM tag_classification_runs
        WHERE task_id=v_task1 AND input_hash=v_hash) <> 1 THEN
        RAISE EXCEPTION 'v1 key created a duplicate run';
    END IF;
    IF NOT EXISTS (SELECT 1 FROM tag_classification_runs
        WHERE id=v_run AND status='queued' AND input_hash_version=1
          AND input_snapshot->'policy' ? 'hash'
          AND NOT (input_snapshot->'policy') ? 'prompt_template') THEN
        RAISE EXCEPTION 'new run does not have a compact v1 snapshot';
    END IF;

    -- 4. Claim, wrong-token CAS, completion consistency
    SELECT c.id,c.claim_token,c.attempt_count,c.claim_expires_at
    INTO v_claim,v_token,v_attempt,v_expires
    FROM claim_tag_classification_runs('check-worker-a',1,60) c;
    IF v_claim IS DISTINCT FROM v_run OR v_attempt<>1 OR v_token IS NULL OR v_expires<=clock_timestamp() THEN
        RAISE EXCEPTION 'claim state is invalid';
    END IF;
    IF EXISTS (SELECT 1 FROM claim_tag_classification_runs('check-worker-b',1,60)) THEN
        RAISE EXCEPTION 'unexpired lease was stolen';
    END IF;

    v_suggestions := jsonb_build_array(
        jsonb_build_object('tag_id',v_tag1,'tag_name','alpha','confidence',0.900,'reason','alpha reason'),
        jsonb_build_object('tag_id',v_tag2,'tag_name','beta','confidence',0.800,'reason','beta reason'));
    SELECT out_completed,out_applied_tag_ids,out_task_event_id
    INTO v_completed,v_applied,v_event
    FROM complete_tag_classification_run(v_run,gen_random_uuid(),v_suggestions,
        ARRAY[v_tag1,v_tag2],NULL,100,'{"input_tokens":10}'::jsonb);
    IF v_completed OR EXISTS (SELECT 1 FROM task_tag_links WHERE classifier_run_id=v_run)
       OR EXISTS (SELECT 1 FROM task_events WHERE task_id=v_task1 AND event_type='classification_applied') THEN
        RAISE EXCEPTION 'wrong-token completion wrote state';
    END IF;

    SELECT out_completed,out_applied_tag_ids,out_task_event_id
    INTO v_completed,v_applied,v_event
    FROM complete_tag_classification_run(v_run,v_token,v_suggestions,
        ARRAY[v_tag1,v_tag2],NULL,100,'{"input_tokens":10}'::jsonb);
    IF NOT v_completed OR v_applied<>ARRAY[v_tag2] OR v_event IS NULL THEN
        RAISE EXCEPTION 'completion did not apply only the new link';
    END IF;
    IF NOT EXISTS (SELECT 1 FROM tag_classification_runs WHERE id=v_run
        AND status='succeeded' AND applied_tag_ids=ARRAY[v_tag2] AND claim_token IS NULL) THEN
        RAISE EXCEPTION 'completed run state is invalid';
    END IF;
    IF NOT EXISTS (SELECT 1 FROM task_tag_links WHERE task_id=v_task1 AND tag_id=v_tag1 AND source='user')
       OR NOT EXISTS (SELECT 1 FROM task_tag_links WHERE task_id=v_task1 AND tag_id=v_tag2
                      AND source='classifier' AND classifier_run_id=v_run) THEN
        RAISE EXCEPTION 'completion overwrote or missed links';
    END IF;
    IF (SELECT confidence FROM task_tag_links
        WHERE task_id=v_task1 AND tag_id=v_tag2 AND classifier_run_id=v_run) <> 0.800 THEN
        RAISE EXCEPTION 'link confidence must come from the suggestion, not the caller';
    END IF;

    SELECT payload INTO v_payload FROM task_events WHERE id=v_event;
    IF v_payload->>'run_id'<>v_run::text
       OR (v_payload->'applied_tag_ids')<>to_jsonb(ARRAY[v_tag2])
       OR (v_payload->>'applied_count')::INTEGER<>1 THEN
        RAISE EXCEPTION 'event payload diverges from run/link state';
    END IF;
    IF enqueue_tag_classification_run(v_task1,'task.updated',3)<>v_run THEN
        RAISE EXCEPTION 'unchanged v1 input did not reuse the succeeded run';
    END IF;

    -- 5. Stale input: task change after claim must skip, not auto-apply old policy
    SELECT enqueue_tag_classification_run(v_task2,'task.updated',3) INTO v_run2;
    SELECT c.id,c.claim_token INTO v_claim,v_token2
    FROM claim_tag_classification_runs('check-worker-c',1,60) c;
    IF v_claim<>v_run2 THEN RAISE EXCEPTION 'task two was not claimed'; END IF;
    UPDATE tasks SET title='Queue task two edited', archived_at=now() WHERE id=v_task2;
    UPDATE tag_classification_policies SET is_enabled=false WHERE id=v_policy;
    SELECT out_completed,out_applied_tag_ids
    INTO v_completed,v_applied
    FROM complete_tag_classification_run(v_run2,v_token2,v_suggestions,
        ARRAY[v_tag1],NULL,10,'{}'::jsonb);
    IF v_completed OR v_applied<>'{}'::uuid[] THEN
        RAISE EXCEPTION 'stale completion was applied';
    END IF;
    UPDATE tasks SET archived_at=NULL WHERE id=v_task2;
    UPDATE tag_classification_policies SET is_enabled=true WHERE id=v_policy;
    IF NOT EXISTS (SELECT 1 FROM tag_classification_runs WHERE id=v_run2
        AND status='skipped' AND error_code='stale_input' AND applied_tag_ids='{}'::uuid[]) THEN
        RAISE EXCEPTION 'stale run is not skipped';
    END IF;
    IF EXISTS (SELECT 1 FROM task_tag_links WHERE classifier_run_id=v_run2)
       OR EXISTS (SELECT 1 FROM task_events WHERE task_id=v_task2 AND event_type='classification_applied') THEN
        RAISE EXCEPTION 'stale completion wrote links or events';
    END IF;

    -- 6. Expiry recovery and terminal failure; same failed input cannot re-enqueue
    SELECT enqueue_tag_classification_run(v_task3,'task.updated',3) INTO v_run3;
    SELECT c.id,c.claim_token,c.attempt_count INTO v_claim,v_token,v_attempt
    FROM claim_tag_classification_runs('check-worker-d',1,1) c;
    IF v_claim<>v_run3 OR v_attempt<>1 THEN RAISE EXCEPTION 'task three claim invalid'; END IF;
    UPDATE tag_classification_runs SET claimed_at=now()-interval '2 seconds',
        claim_expires_at=now()-interval '1 second' WHERE id=v_run3;
    SELECT c.id,c.claim_token,c.attempt_count INTO v_claim,v_token2,v_attempt
    FROM claim_tag_classification_runs('check-worker-e',1,60) c;
    IF v_claim<>v_run3 OR v_attempt<>2 OR v_token2=v_token THEN
        RAISE EXCEPTION 'expired claim was not reclaimed as attempt 2';
    END IF;
    UPDATE tag_classification_runs SET attempt_count=max_attempts,
        claimed_at=now()-interval '2 seconds',
        claim_expires_at=now()-interval '1 second' WHERE id=v_run3;
    SELECT count(*) INTO v_count FROM claim_tag_classification_runs('check-worker-f',1,60);
    IF v_count<>0 THEN RAISE EXCEPTION 'max-attempt run was claimed'; END IF;
    IF NOT EXISTS (SELECT 1 FROM tag_classification_runs WHERE id=v_run3
        AND status='failed' AND error_code='max_attempts_exhausted' AND claim_token IS NULL) THEN
        RAISE EXCEPTION 'max-attempt run is not terminally failed';
    END IF;
    IF enqueue_tag_classification_run(v_task3,'task.updated',3)<>v_run3 THEN
        RAISE EXCEPTION 'failed v1 input was re-enqueued despite permanent key';
    END IF;
    IF (SELECT count(*) FROM tag_classification_runs WHERE task_id=v_task3 AND input_hash_version=1)<>1 THEN
        RAISE EXCEPTION 'failed v1 input exceeded max_attempts by creating a new run';
    END IF;

    -- 7. Retryable/non-retryable CAS failure path
    SELECT enqueue_tag_classification_run(v_task4,'task.updated',3) INTO v_run2;
    SELECT c.id,c.claim_token INTO v_claim,v_token3
    FROM claim_tag_classification_runs('check-worker-g',1,60) c;
    IF v_claim<>v_run2 THEN RAISE EXCEPTION 'task four was not claimed'; END IF;
    BEGIN
        PERFORM complete_tag_classification_run(
            v_run2,v_token3,'[]'::jsonb,ARRAY[v_tag2],NULL,1,'{}'::jsonb);
        RAISE EXCEPTION 'applied tag without a suggestion was accepted' USING ERRCODE='P0001';
    EXCEPTION WHEN check_violation THEN
        NULL;
    END;
    IF NOT EXISTS (SELECT 1 FROM tag_classification_runs WHERE id=v_run2
        AND status='running' AND claim_token=v_token3) THEN
        RAISE EXCEPTION 'rejected completion changed run state';
    END IF;
    IF fail_tag_classification_run(v_run2,v_token3,'model_timeout','retry',true)<>'queued' THEN
        RAISE EXCEPTION 'retryable failure did not requeue';
    END IF;
    IF NOT EXISTS (SELECT 1 FROM tag_classification_runs WHERE id=v_run2
        AND status='queued' AND attempt_count=1 AND claim_token IS NULL AND error_code='model_timeout') THEN
        RAISE EXCEPTION 'retryable failure state is invalid';
    END IF;
    SELECT c.id,c.claim_token,c.attempt_count INTO v_claim,v_token3,v_attempt
    FROM claim_tag_classification_runs('check-worker-h',1,60) c;
    IF v_claim<>v_run2 OR v_attempt<>2 THEN RAISE EXCEPTION 'retry was not attempt 2'; END IF;
    IF fail_tag_classification_run(v_run2,v_token3,'schema_invalid','terminal',false)<>'failed' THEN
        RAISE EXCEPTION 'non-retryable failure did not fail';
    END IF;
    IF NOT EXISTS (SELECT 1 FROM tag_classification_runs WHERE id=v_run2
        AND status='failed' AND finished_at IS NOT NULL AND claim_token IS NULL) THEN
        RAISE EXCEPTION 'terminal failure state is invalid';
    END IF;

    -- 8. Permanent v1 key vs legacy NULL-version history
    INSERT INTO tag_classification_runs(
        policy_id,task_id,workspace_id,status,input_hash,input_hash_version,
        attempt_count,max_attempts,finished_at)
    VALUES (v_policy,v_task1,v_ws,'succeeded',v_hash,NULL,0,3,now()),
           (v_policy,v_task1,v_ws,'succeeded',v_hash,NULL,0,3,now());
    IF (SELECT count(*) FROM tag_classification_runs
        WHERE task_id=v_task1 AND input_hash=v_hash AND input_hash_version IS NULL)<>2 THEN
        RAISE EXCEPTION 'legacy NULL-version history was not preserved';
    END IF;
    BEGIN
        INSERT INTO tag_classification_runs(
            policy_id,task_id,workspace_id,status,input_hash,input_hash_version,
            attempt_count,max_attempts,finished_at)
        VALUES (v_policy,v_task1,v_ws,'succeeded',v_hash,1,0,3,now());
        RAISE EXCEPTION 'v1 permanent key accepted a duplicate' USING ERRCODE='P0001';
    EXCEPTION WHEN unique_violation THEN NULL;
    END;

    -- Direct SQL cannot bypass the v1 key by creating an active NULL-version row.
    BEGIN
        INSERT INTO tag_classification_runs(
            policy_id,task_id,workspace_id,status,input_hash,input_hash_version,
            attempt_count,max_attempts)
        VALUES (v_policy,v_task4,v_ws,'queued',repeat('e',64),NULL,0,3);
        RAISE EXCEPTION 'active NULL-version run was accepted' USING ERRCODE='P0001';
    EXCEPTION WHEN check_violation THEN NULL;
    END;

    RAISE NOTICE 'check_queue: all assertions passed';
END
$check_queue$;

ROLLBACK;
