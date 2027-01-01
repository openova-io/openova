-- The sender domains of products (ADR-0044 N12). Additive only.

-- One row is one registration: another domain makes a new row with a new id
-- and a new key, so what was proven for one never counts for another. The row
-- goes with its caller, and with the deletion of its Organization when it is
-- older than that: created_at is written once, by this service's clock.
create table sender_domains (
    id            text        primary key,         -- ULID; the DKIM selector is made of it
    caller_id     text        not null unique references product_callers (id) on delete cascade,
    domain        text        not null,
    dkim_record   text        not null,            -- the value to publish, with the public key
    sealed_key_id text        not null,            -- the vault key that opens sealed_key
    sealed_key    bytea       not null,            -- the private key, bound to this row's id
    state         text        not null default 'pending'
                  check (state in ('pending', 'verified', 'taken', 'unusable')),
    dkim_state    text        not null default 'unread'
                  check (dkim_state in ('found', 'missing', 'different', 'unread')),
    dmarc_state   text        not null default 'unread'
                  check (dmarc_state in ('found', 'missing', 'different', 'unread')),
    created_at    timestamptz not null,
    claimed_at    timestamptz,                     -- start of the last check; only that check may write
    checked_at    timestamptz,                     -- the last check that ended
    found_at      timestamptz,                     -- the last time every record was read and right
    next_check_at timestamptz not null
);

-- Several products may ask for a domain, one at a time may send from it.
create unique index sender_domains_verified on sender_domains (domain) where state = 'verified';
create index sender_domains_due on sender_domains (next_check_at);
