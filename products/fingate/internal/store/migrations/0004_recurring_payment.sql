-- Migration 0004 of the open-banking product: the recurring payments of a consent.
--
-- A variable recurring payment consent pays many times. Such a payment is a row of payment with
-- recurring set, the instructed amount as the decimal text the client sent and the body of the
-- call kept byte for byte. A consent still has at most one payment that is not recurring: the
-- unique constraint on consent_id becomes a unique index over those rows only. The rows of one
-- consent are read in the order of their creation when its limits are checked.

ALTER TABLE payment
    ADD COLUMN recurring boolean NOT NULL DEFAULT false,
    ADD COLUMN amount    text    NOT NULL DEFAULT '',
    ADD COLUMN currency  text    NOT NULL DEFAULT '',
    ADD COLUMN request   json;

ALTER TABLE payment DROP CONSTRAINT payment_consent_id_key;

CREATE UNIQUE INDEX payment_one_per_consent ON payment (consent_id) WHERE NOT recurring;

CREATE INDEX payment_by_consent ON payment (consent_id, created_at, id);

ALTER TABLE payment ADD CONSTRAINT payment_recurring_amount
    CHECK (NOT recurring OR (amount <> '' AND currency <> '' AND request IS NOT NULL));
