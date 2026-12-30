-- Migration 0002 of the open-banking product: the idempotency keys and the payments.
--
-- idempotency holds one row per key a client sent to a creating operation, with the hash of the
-- body and the resource the first call made. A row is live until expires_at; a later call with
-- the same key replaces it only after that moment. payment holds one row per payment made on a
-- consent: consent_id is unique, so a payment consent pays once whatever key the client sends.
-- ledger_id stays empty until the ledger accepted the payment, so a call that broke between the
-- two writes is resumed by the same key and never submitted twice.

CREATE TABLE idempotency (
    client_id  text NOT NULL,
    operation  text NOT NULL,
    key        text NOT NULL,
    hash       text NOT NULL,
    resource   text NOT NULL,
    created_at timestamptz NOT NULL,
    expires_at timestamptz NOT NULL,
    PRIMARY KEY (client_id, operation, key)
);

CREATE TABLE payment (
    id            text PRIMARY KEY,
    consent_id    text NOT NULL UNIQUE REFERENCES consent (id),
    client_id     text NOT NULL,
    ledger_id     text NOT NULL,
    status        text NOT NULL CHECK (status IN ('pending', 'accepted', 'settled', 'rejected')),
    status_reason text NOT NULL,
    status_at     timestamptz NOT NULL,
    created_at    timestamptz NOT NULL
);

-- A settled or rejected payment keeps its status: whatever writes the table, the status never
-- moves out of either.
CREATE FUNCTION payment_final_status() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF OLD.status IN ('settled', 'rejected') AND NEW.status <> OLD.status THEN
        RAISE EXCEPTION 'payment % is %, not %', OLD.id, OLD.status, NEW.status USING ERRCODE = 'check_violation';
    END IF;
    RETURN NEW;
END;
$$;

CREATE TRIGGER payment_final_status BEFORE UPDATE ON payment
    FOR EACH ROW EXECUTE FUNCTION payment_final_status();
