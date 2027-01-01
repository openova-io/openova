-- The next key of a sender domain, and the service account behind a domain and
-- a notice (ADR-0044). Additive only.

-- The identity Kubernetes gave the service account of the caller. A later
-- Organization of the same name has another one. A row without it is nobody's:
-- it signs nothing until its domain is named again.
alter table sender_domains add column account        text not null default '';
alter table notices        add column caller_account text not null default '';

-- The next key waits beside the one in use. When its record was read it becomes
-- id, dkim_record and the sealed key of the row; created_at stays.
alter table sender_domains
    add column next_id            text,            -- ULID; the selector of the next key
    add column next_record        text,
    add column next_sealed_key_id text,
    add column next_sealed_key    bytea,           -- bound to next_id
    add column next_state         text
               check (next_state in ('found', 'missing', 'different', 'unread')),
    add column next_at            timestamptz,     -- when it was asked for
    add column next_seen_at       timestamptz,     -- when its record was read first
    add column old_id             text,            -- the key before; its private half is gone
    add column old_until          timestamptz,     -- until then its record stays published
    add constraint next_key_is_whole check (
        num_nulls(next_id, next_record, next_sealed_key_id, next_sealed_key, next_state, next_at) in (0, 6));
