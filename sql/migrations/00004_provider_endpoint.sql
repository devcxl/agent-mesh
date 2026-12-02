-- ============================================================================
-- 00004: Provider Endpoint Referential Integrity
-- Depends on 00001_init.sql.
-- A model provider that routes through an internal device endpoint must not be
-- silently detached when that endpoint is deleted: deletion now fails explicitly
-- (ON DELETE RESTRICT) and the operator must repoint or delete the provider first.
-- tools.device_endpoint_id and agent_delegations.target_endpoint_id intentionally
-- remain ON DELETE SET NULL; this migration only tightens the provider reference.
-- ============================================================================

-- +goose Up

ALTER TABLE model_providers
    DROP CONSTRAINT IF EXISTS model_providers_device_endpoint_id_fkey;
ALTER TABLE model_providers
    ADD CONSTRAINT model_providers_device_endpoint_id_fkey
    FOREIGN KEY (device_endpoint_id)
    REFERENCES device_endpoints(id)
    ON DELETE RESTRICT;

-- +goose Down

ALTER TABLE model_providers
    DROP CONSTRAINT IF EXISTS model_providers_device_endpoint_id_fkey;
ALTER TABLE model_providers
    ADD CONSTRAINT model_providers_device_endpoint_id_fkey
    FOREIGN KEY (device_endpoint_id)
    REFERENCES device_endpoints(id)
    ON DELETE SET NULL;
