CREATE TABLE sep_integrations (
    integration_id VARCHAR(100) PRIMARY KEY,
    signing_key_id VARCHAR(100) NOT NULL UNIQUE,
    config JSONB NOT NULL,
    CHECK (config->>'integration_id' IS NOT DISTINCT FROM integration_id),
    CHECK (config->>'signing_key_id' IS NOT DISTINCT FROM signing_key_id)
);

-- Reserve the legacy identity even while it is disabled or edited by the old app.
CREATE FUNCTION sep_check_integration_identity() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE
    legacy JSONB;
BEGIN
    PERFORM pg_advisory_xact_lock(174239211, 199);
    IF TG_TABLE_NAME = 'settings' THEN
        legacy := NULLIF(NEW.value, '')::jsonb;
        IF EXISTS (SELECT 1 FROM sep_integrations WHERE integration_id = legacy->>'integration_id' OR signing_key_id = legacy->>'signing_key_id') THEN
            RAISE unique_violation USING MESSAGE = 'SEP identity conflicts with another integration';
        END IF;
    ELSIF EXISTS (SELECT 1 FROM settings WHERE key = 'sep_integration_v1'
                  AND (NULLIF(value, '')::jsonb->>'integration_id' = NEW.integration_id OR NULLIF(value, '')::jsonb->>'signing_key_id' = NEW.signing_key_id)) THEN
        RAISE unique_violation USING MESSAGE = 'SEP identity conflicts with the legacy integration';
    END IF;
    RETURN NEW;
END;
$$;

CREATE TRIGGER sep_integration_identity BEFORE INSERT OR UPDATE ON sep_integrations
    FOR EACH ROW EXECUTE FUNCTION sep_check_integration_identity();
CREATE TRIGGER sep_legacy_identity BEFORE INSERT OR UPDATE ON settings
    FOR EACH ROW WHEN (NEW.key = 'sep_integration_v1') EXECUTE FUNCTION sep_check_integration_identity();
