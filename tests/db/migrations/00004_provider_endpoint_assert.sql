-- Assertions for 00004: model_providers.device_endpoint_id is ON DELETE RESTRICT.
-- Fixture rows are created by run.sh in a disposable upgrade DB.
DO $$
DECLARE
    provider UUID := '00000000-0000-4000-8000-000000000010';
    endpoint UUID := '00000000-0000-4000-8000-000000000011';
    device UUID := '00000000-0000-4000-8000-000000000012';
    blocked BOOLEAN := false;
BEGIN
    IF NOT EXISTS (
        SELECT 1
        FROM pg_constraint
        WHERE conname = 'model_providers_device_endpoint_id_fkey'
          AND conrelid = 'model_providers'::regclass
          AND confdeltype = 'r'
    ) THEN
        RAISE EXCEPTION 'model_providers.device_endpoint_id is not ON DELETE RESTRICT';
    END IF;

    BEGIN
        DELETE FROM device_endpoints WHERE id = endpoint;
        RAISE EXCEPTION 'referenced device endpoint was deleted despite ON DELETE RESTRICT';
    EXCEPTION
        WHEN foreign_key_violation THEN
            blocked := true;
    END;

    IF NOT blocked THEN
        RAISE EXCEPTION 'expected a foreign_key_violation when deleting a referenced provider endpoint';
    END IF;

    IF NOT EXISTS (SELECT 1 FROM device_endpoints WHERE id = endpoint) THEN
        RAISE EXCEPTION 'endpoint disappeared after a blocked delete';
    END IF;

    DELETE FROM model_providers WHERE id = provider;
    DELETE FROM device_endpoints WHERE id = endpoint;
    DELETE FROM devices WHERE id = device;

    IF EXISTS (SELECT 1 FROM device_endpoints WHERE id = endpoint) THEN
        RAISE EXCEPTION 'unreferenced endpoint cleanup failed';
    END IF;
END $$;
