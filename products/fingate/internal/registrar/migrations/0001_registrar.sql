-- The registrar's two tables, read by the partner portal.
--
-- registrar_clients holds one row for each partner client the registrar asks the sign-in
-- service for. The registrar holds no credential there: the row is the request it writes as a
-- PartnerClient object in the Organization's namespace (redirect_uris, certificate_thumbprint
-- and desired are that object's spec), and state is the organization controller's answer read
-- from the object's status: 'requested' until the controller has answered the spec the row
-- holds, then 'ready' or 'refused' with the controller's reason in message. The objects are a
-- projection of this table: an object without a row is deleted. A row is written only when
-- version is still the one read.
CREATE TABLE registrar_clients (
    client_id              text PRIMARY KEY,
    partner_id             text NOT NULL,
    application_id         text NOT NULL,
    redirect_uris          text[] NOT NULL,
    certificate_thumbprint text NOT NULL DEFAULT '',
    desired                text NOT NULL CHECK (desired IN ('active', 'suspended')),
    state                  text NOT NULL CHECK (state IN ('requested', 'ready', 'refused')),
    message                text NOT NULL,
    version                bigint NOT NULL DEFAULT 0,
    updated_at             timestamptz NOT NULL
);

-- registrar_certificate_requests holds one partner certificate request each. The portal adds a
-- pending row; the registrar signs it or refuses it. A request that held a private key is
-- refused and its text erased. claimed_by names the registrar that works on the row and
-- claimed_until is the end of its lease: a registrar writes the outcome only while both still
-- name it and the lease runs.
CREATE TABLE registrar_certificate_requests (
    id             bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    partner_id     text NOT NULL,
    application_id text NOT NULL,
    request        text NOT NULL,
    state          text NOT NULL DEFAULT 'pending' CHECK (state IN ('pending', 'issued', 'refused')),
    message        text NOT NULL DEFAULT '',
    certificate    text NOT NULL DEFAULT '',
    serial         text NOT NULL DEFAULT '',
    sha256         text NOT NULL DEFAULT '',
    not_after      timestamptz,
    created_at     timestamptz NOT NULL DEFAULT now(),
    claimed_by     text NOT NULL DEFAULT '',
    claimed_until  timestamptz,
    finished_at    timestamptz
);

CREATE INDEX registrar_certificate_requests_pending ON registrar_certificate_requests (id) WHERE state = 'pending';

-- registrar_signings records each call to the PKI before it is made ('signing'), the serial of
-- the certificate it returned before the certificate is recorded on its request ('signed'), and
-- then that the certificate was recorded ('issued') or refused by the PKI ('refused'). A row left
-- 'signed' is a certificate the PKI signed whose claim ran out before it was recorded: it was
-- never answered and no client row holds its thumbprint, so it is honoured nowhere. Every time
-- is the database's own.
CREATE TABLE registrar_signings (
    id          bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    request_id  bigint NOT NULL REFERENCES registrar_certificate_requests (id),
    holder      text NOT NULL,
    lease_until timestamptz NOT NULL,
    started_at  timestamptz NOT NULL DEFAULT now(),
    state       text NOT NULL DEFAULT 'signing' CHECK (state IN ('signing', 'signed', 'issued', 'refused')),
    serial      text NOT NULL DEFAULT ''
);

-- A new row wakes the registrar at once; a registrar that starts, or whose listening connection
-- is made again, runs a pass, which finds any row whose notice was missed.
CREATE FUNCTION registrar_request_added() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    PERFORM pg_notify('registrar_certificate_requests', NEW.id::text);
    RETURN NEW;
END
$$;

CREATE TRIGGER registrar_request_added AFTER INSERT ON registrar_certificate_requests
    FOR EACH ROW EXECUTE FUNCTION registrar_request_added();
