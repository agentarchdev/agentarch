-- Durable outbox for board writes. The control plane coalesces pending moves,
-- deduplicates comments by marker, and paces each workspace's GitHub calls
-- from one worker instead of firing every handoff at once.
CREATE TABLE board_outbox (
    id bigserial PRIMARY KEY,
    workspace text NOT NULL,
    provider text NOT NULL DEFAULT 'github',
    project text NOT NULL,
    item text NOT NULL,
    kind text NOT NULL CHECK (kind IN ('move', 'comment')),
    idempotency_key text NOT NULL UNIQUE,
    payload jsonb NOT NULL,
    state text NOT NULL DEFAULT 'pending' CHECK (state IN ('pending', 'inflight', 'done', 'failed')),
    attempts integer NOT NULL DEFAULT 0,
    max_attempts integer NOT NULL DEFAULT 5,
    next_attempt_at timestamptz NOT NULL DEFAULT now(),
    lease_until timestamptz,
    error_code text NOT NULL DEFAULT '',
    last_error text NOT NULL DEFAULT '',
    result jsonb NOT NULL DEFAULT '{}'::jsonb,
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now()
);

-- Only one pending move per card is kept: a newer column replaces the older
-- pending payload, so a burst of stage updates costs one GraphQL operation.
CREATE UNIQUE INDEX board_outbox_pending_move
    ON board_outbox (workspace, provider, project, item)
    WHERE kind = 'move' AND state = 'pending';

CREATE INDEX board_outbox_due
    ON board_outbox (next_attempt_at, id)
    WHERE state IN ('pending', 'inflight');
