-- One row per registration a developer submits through the portal. The row is a request and
-- never a partner: partners come from the definitions alone. Only the portal screens read it.
CREATE TABLE onboarding_request (
    id           bigint      GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    partner_id   text        NOT NULL,
    legal_name   text        NOT NULL,
    application  jsonb       NOT NULL,
    submitted_by text        NOT NULL,
    state        text        NOT NULL DEFAULT 'submitted' CHECK (state IN ('submitted', 'approved', 'declined')),
    decided_by   text        NOT NULL DEFAULT '',
    created_at   timestamptz NOT NULL,
    decided_at   timestamptz,
    CHECK ((state = 'submitted') = (decided_at IS NULL))
);

CREATE INDEX onboarding_request_submitted_by ON onboarding_request (submitted_by, id);
