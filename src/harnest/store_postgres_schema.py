"""PostgreSQL schema owned by the built-in Harnest store."""

SCHEMA_VERSION = 7
SCHEMA_LOCK = 489_867_841_435_466_307

SCHEMA_SQL = """
CREATE TABLE IF NOT EXISTS harnest_schema_migrations (
    component text PRIMARY KEY,
    version integer NOT NULL,
    applied_at timestamptz NOT NULL DEFAULT now()
);
CREATE TABLE IF NOT EXISTS harnest_sessions (
    user_id text NOT NULL,
    session_id text NOT NULL,
    state jsonb NOT NULL,
    application_data jsonb NOT NULL DEFAULT '{}'::jsonb,
    expires_at timestamptz,
    ttl_seconds double precision,
    hidden boolean NOT NULL DEFAULT false,
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (user_id, session_id)
);
ALTER TABLE harnest_sessions
ADD COLUMN IF NOT EXISTS application_data jsonb NOT NULL DEFAULT '{}'::jsonb;
ALTER TABLE harnest_sessions
ADD COLUMN IF NOT EXISTS expires_at timestamptz;
ALTER TABLE harnest_sessions
ADD COLUMN IF NOT EXISTS ttl_seconds double precision;
ALTER TABLE harnest_sessions
ADD COLUMN IF NOT EXISTS hidden boolean NOT NULL DEFAULT false;
CREATE INDEX IF NOT EXISTS idx_harnest_sessions_expires_at
ON harnest_sessions (expires_at)
WHERE expires_at IS NOT NULL;
CREATE TABLE IF NOT EXISTS harnest_a2a_tasks (
    application_id text NOT NULL,
    user_id text NOT NULL,
    task_id text NOT NULL,
    context_id text NOT NULL,
    status smallint NOT NULL,
    status_timestamp timestamptz,
    payload bytea NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (application_id, user_id, task_id)
);
CREATE INDEX IF NOT EXISTS harnest_a2a_tasks_by_owner
ON harnest_a2a_tasks (
    application_id, user_id, status_timestamp DESC NULLS LAST, task_id DESC
);
CREATE INDEX IF NOT EXISTS harnest_a2a_tasks_by_context
ON harnest_a2a_tasks (
    application_id, user_id, context_id,
    status_timestamp DESC NULLS LAST, task_id DESC
);
CREATE INDEX IF NOT EXISTS harnest_a2a_tasks_by_status
ON harnest_a2a_tasks (
    application_id, user_id, status,
    status_timestamp DESC NULLS LAST, task_id DESC
);
CREATE INDEX IF NOT EXISTS harnest_a2a_tasks_by_context_status
ON harnest_a2a_tasks (
    application_id, user_id, context_id, status,
    status_timestamp DESC NULLS LAST, task_id DESC
);
INSERT INTO harnest_schema_migrations(component, version)
VALUES ('store', 7)
ON CONFLICT (component) DO UPDATE
SET version=EXCLUDED.version, applied_at=now()
WHERE harnest_schema_migrations.version < EXCLUDED.version;
"""

__all__ = ["SCHEMA_LOCK", "SCHEMA_SQL", "SCHEMA_VERSION"]
