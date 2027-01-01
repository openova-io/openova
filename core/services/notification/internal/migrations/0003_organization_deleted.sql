-- What a deleted Organization or an erased person leaves behind goes with them
-- (ADR-0044 N15). Additive only.

-- When a caller last said its name and its type itself. The deletion of an
-- Organization removes what was said before it, never what a later Organization
-- of the same name says. The rows of today count as said now, so that a
-- deletion the stream still holds cannot take a running Organization's types.
alter table product_callers add column named_at     timestamptz not null default now();
alter table notice_types    add column confirmed_at timestamptz not null default now();

create index notices_caller   on notices (caller_id text_pattern_ops);
create index outbox_of_notice on outbox (notice_id);

-- An event outlives its notice: it still has to leave. A delivery does not.
alter table outbox alter column notice_id drop not null;
alter table outbox add constraint delivery_has_notice check (kind = 'event' or notice_id is not null);
create index outbox_without_notice on outbox (done_at) where notice_id is null;

-- One row per answered erasure. The answer names no person; a repeated request
-- sends it again.
create table erasures (
    id      text        primary key,               -- the erasure id of the request
    answer  jsonb       not null,
    done_at timestamptz not null
);
