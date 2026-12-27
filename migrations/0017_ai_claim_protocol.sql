-- +goose Up
-- +goose StatementBegin
-- Stop and drain the old app first. It dispatched before updating the row.
-- An open connection can indicate overlap, but absence cannot prove a drain.
LOCK TABLE ai_conversation, ai_pending_action IN ACCESS EXCLUSIVE MODE;
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM pg_stat_activity
               WHERE datname = current_database() AND pid <> pg_backend_pid()
                 AND backend_type = 'client backend' AND usename = current_user) THEN
        RAISE EXCEPTION 'stop and drain other application connections before upgrading assistant claims';
    END IF;
END $$;

ALTER TABLE ai_conversation ADD COLUMN upgrade_hold BOOLEAN NOT NULL DEFAULT FALSE;
UPDATE ai_conversation c SET upgrade_hold = TRUE
WHERE EXISTS (
    SELECT FROM ai_pending_action a WHERE a.conversation_id = c.id
      AND (a.status NOT IN ('applied','rejected')
           OR jsonb_typeof(a.result_jsonb->'content') IS DISTINCT FROM 'string'
           OR jsonb_typeof(a.result_jsonb->'is_error') IS DISTINCT FROM 'boolean')
);

-- Both old and new readers must refuse the original pending rows. Keep all
-- decisions, inputs, timestamps and provider results exactly as recorded.
UPDATE ai_pending_action SET status='legacy_pending' WHERE status='pending';
ALTER TABLE ai_pending_action ADD CONSTRAINT ai_no_unclaimed_v1 CHECK (status <> 'pending');

-- Legacy Resolve updated the decision and result together, unconditionally.
-- Only a new claim may change status, and never provide an outcome with it.
CREATE FUNCTION ai_check_claim() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF OLD.status <> 'pending_v2' OR NEW.status NOT IN ('applied','rejected')
       OR OLD.result_jsonb IS NOT NULL OR NEW.result_jsonb IS NOT NULL
       OR (OLD.id,OLD.conversation_id,OLD.message_id,OLD.tool_use_id,OLD.tool_name,OLD.tool_input_jsonb)
          IS DISTINCT FROM
          (NEW.id,NEW.conversation_id,NEW.message_id,NEW.tool_use_id,NEW.tool_name,NEW.tool_input_jsonb)
       OR EXISTS (SELECT FROM ai_conversation WHERE id=OLD.conversation_id AND upgrade_hold) THEN
        RAISE EXCEPTION 'assistant action requires reconciliation';
    END IF;
    RETURN NEW;
END $$;
CREATE TRIGGER ai_check_claim BEFORE UPDATE OF status ON ai_pending_action
FOR EACH ROW EXECUTE FUNCTION ai_check_claim();
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
LOCK TABLE ai_conversation, ai_pending_action IN ACCESS EXCLUSIVE MODE;
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM pg_stat_activity
               WHERE datname = current_database() AND pid <> pg_backend_pid()
                 AND backend_type = 'client backend' AND usename = current_user) THEN
        RAISE EXCEPTION 'stop and drain other application connections before downgrading assistant claims';
    END IF;
    IF EXISTS (SELECT FROM ai_conversation WHERE upgrade_hold)
       OR EXISTS (SELECT FROM ai_pending_action
                  WHERE status NOT IN ('applied','rejected')
                     OR jsonb_typeof(result_jsonb->'content') IS DISTINCT FROM 'string'
                     OR jsonb_typeof(result_jsonb->'is_error') IS DISTINCT FROM 'boolean') THEN
        RAISE EXCEPTION 'cannot downgrade with unresolved assistant actions';
    END IF;
END $$;
DROP TRIGGER ai_check_claim ON ai_pending_action;
DROP FUNCTION ai_check_claim();
ALTER TABLE ai_pending_action DROP CONSTRAINT ai_no_unclaimed_v1;
ALTER TABLE ai_conversation DROP COLUMN upgrade_hold;
-- +goose StatementEnd
