-- The notice types of products (ADR-0044 N7, N11). Additive only.

-- A product is one service account in the namespace of its Organization.
create table product_callers (
    id           text        primary key,          -- organization/<namespace>/<service account>
    organization text        not null,
    display_name text        not null,             -- what the recipient reads
    created_at   timestamptz not null,
    updated_at   timestamptz not null
);

create index product_callers_organization on product_callers (organization);

-- Each row is one version and its definition never changes: a new text retires
-- the row and adds another, so that a waiting notice keeps the text it was
-- accepted with.
create table notice_types (
    id         text        primary key,            -- ULID
    caller_id  text        not null references product_callers (id),
    name       text        not null,
    definition jsonb       not null,               -- texts and the schema of the values
    created_at timestamptz not null,
    retired_at timestamptz                         -- null: the version in use
);

create unique index notice_types_current on notice_types (caller_id, name) where retired_at is null;
create index notice_types_caller on notice_types (caller_id);

-- Null: the notice is one of the image's catalogue.
alter table notices add column notice_type_id text references notice_types (id);

create index notices_notice_type on notices (notice_type_id) where notice_type_id is not null;
