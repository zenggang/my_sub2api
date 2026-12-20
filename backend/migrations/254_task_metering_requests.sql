-- Optional internal request correlation only. No change to usage_logs or billing deduplication.
-- The restricted reader gets SELECT on this table explicitly when the feature is enabled.
CREATE TABLE IF NOT EXISTS public.task_metering_requests (
    scope TEXT NOT NULL CHECK (scope ~ '^[0-9a-f]{64}$'),
    execution_epoch BIGINT NOT NULL CHECK (execution_epoch > 0),
    branch_id TEXT NOT NULL,
    attempt_id TEXT COLLATE "C" PRIMARY KEY,
    route TEXT NOT NULL CHECK (route IN ('primary', 'fallback')),
    role TEXT NOT NULL CHECK (role IN ('main', 'specialist')),
    started_ms BIGINT NOT NULL CHECK (started_ms > 0),
    api_key_id BIGINT NOT NULL CHECK (api_key_id > 0),
    request_id TEXT NOT NULL CHECK (request_id LIKE 'client:%'),
    state TEXT NOT NULL CHECK (state IN ('recorded', 'not_billed', 'conflict')),
    created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

REVOKE ALL ON TABLE public.task_metering_requests FROM PUBLIC;

CREATE INDEX IF NOT EXISTS task_metering_requests_scope_attempt_idx
    ON public.task_metering_requests (scope, attempt_id);
