-- Exact local admission evidence, not proof of Provider dispatch or billing.
-- Original IDs intentionally have no foreign keys: deleting a Run must not
-- reopen its coordinate or erase correlation with retained dispatch audits.
-- Historical child rows cannot be assigned a coordinate without evidence.
CREATE TABLE ai_workflow_model_admissions (
    source_agent_run_id BIGINT PRIMARY KEY CHECK (source_agent_run_id > 0),
    workflow_run_id BIGINT NOT NULL CHECK (workflow_run_id > 0),
    workflow_version_id BIGINT NOT NULL CHECK (workflow_version_id > 0),
    agent_id BIGINT NOT NULL CHECK (agent_id > 0),
    step_id VARCHAR(80) NOT NULL CHECK (length(step_id) > 0),
    iteration INT NOT NULL CHECK (iteration >= -1),
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    UNIQUE (workflow_run_id, step_id, iteration)
);
