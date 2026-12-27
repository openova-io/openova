-- ADR-0044: the notification service's own database, first step.

-- Child Sovereigns that may call from outside. A caller inside this Sovereign
-- has no row: the API server answers for it.
CREATE TABLE callers (
    id           text        PRIMARY KEY,
    display_name text        NOT NULL,
    subject      text        NOT NULL,
    state        text        NOT NULL DEFAULT 'active' CHECK (state IN ('active', 'suspended')),
    created_at   timestamptz NOT NULL,
    updated_at   timestamptz NOT NULL
);

-- Public signing keys. The unique thumbprint keeps one key from standing for
-- two callers.
CREATE TABLE caller_keys (
    thumbprint    bytea       PRIMARY KEY,
    caller_id     text        NOT NULL REFERENCES callers (id) ON DELETE CASCADE,
    cluster       text        NOT NULL,
    kid           text        NOT NULL,
    jwk           jsonb       NOT NULL,
    registered_at timestamptz NOT NULL,
    valid_until   timestamptz            -- set when a newer set replaced it
);
CREATE INDEX caller_keys_by_caller ON caller_keys (caller_id, kid);

CREATE TABLE notices (
    id                 text        PRIMARY KEY,           -- ULID
    caller_id          text        NOT NULL,
    caller_kind        text        NOT NULL CHECK (caller_kind IN ('service', 'organization', 'sovereign')),
    caller_name        text        NOT NULL,
    notice             text        NOT NULL,
    credential         boolean     NOT NULL,
    language           text        NOT NULL DEFAULT '',
    recipient          jsonb,                             -- NULL after recipient_erase_at
    recipient_hash     bytea       NOT NULL,
    plain_values       jsonb,
    sealed_values      bytea,
    sealed_key_id      text,
    state              text        NOT NULL DEFAULT 'queued' CHECK (state IN ('queued', 'sent', 'delivered', 'failed')),
    channel            text        NOT NULL DEFAULT '',
    reason             text        NOT NULL DEFAULT '',
    provider_ref       text        NOT NULL DEFAULT '',
    expires_at         timestamptz,
    created_at         timestamptz NOT NULL,
    updated_at         timestamptz NOT NULL,
    recipient_erase_at timestamptz,                       -- last state + 7 days
    delete_at          timestamptz NOT NULL,              -- created + 90 days
    CONSTRAINT credential_is_sealed  CHECK (NOT credential OR plain_values IS NULL),
    CONSTRAINT credential_expires    CHECK (NOT credential OR (expires_at IS NOT NULL AND expires_at <= created_at + interval '15 minutes')),
    CONSTRAINT credential_is_deleted CHECK (state = 'queued' OR sealed_values IS NULL),
    CONSTRAINT sealed_names_its_key  CHECK ((sealed_values IS NULL) = (sealed_key_id IS NULL))
);
CREATE INDEX notices_to_expire ON notices (expires_at) WHERE state = 'queued';
CREATE INDEX notices_to_erase  ON notices (recipient_erase_at) WHERE recipient IS NOT NULL;
CREATE INDEX notices_to_delete ON notices (delete_at);

CREATE TABLE idempotency_keys (
    caller_id    text        NOT NULL,
    key          text        NOT NULL,
    notice_id    text        NOT NULL REFERENCES notices (id) ON DELETE CASCADE,
    request_mac  bytea       NOT NULL,
    mac_key_id   text        NOT NULL,
    expires_at   timestamptz NOT NULL,                    -- created + 24 hours
    PRIMARY KEY (caller_id, key)
);
CREATE INDEX idempotency_keys_to_delete ON idempotency_keys (expires_at);

CREATE TABLE outbox (
    id              bigint      GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    notice_id       text        NOT NULL REFERENCES notices (id) ON DELETE CASCADE,
    kind            text        NOT NULL CHECK (kind IN ('delivery', 'event')),
    subject         text        NOT NULL DEFAULT '',
    event_id        text        NOT NULL DEFAULT '',
    payload         jsonb,                                -- an event's envelope
    attempts        integer     NOT NULL DEFAULT 0,
    next_attempt_at timestamptz NOT NULL,
    lease_token     text,
    leased_until    timestamptz,
    done_at         timestamptz,
    CONSTRAINT event_has_payload CHECK (kind = 'delivery' OR (payload IS NOT NULL AND subject <> '' AND event_id <> ''))
);
CREATE INDEX outbox_due ON outbox (kind, next_attempt_at, id) WHERE done_at IS NULL;
CREATE INDEX outbox_by_notice ON outbox (notice_id, kind, id) WHERE done_at IS NULL;
