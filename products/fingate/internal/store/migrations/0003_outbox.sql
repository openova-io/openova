-- Migration 0003 of the open-banking product: the outbox of event notifications, their deliveries
-- and the event subscriptions of the partners.
--
-- outbox holds one row per event: a change of state of a consent or a change of status of a
-- payment, written in the same transaction as that change, so an event is never lost and never
-- invented. jti is the identifier the partner sees. published_at is set when the event reached
-- the partner, by a delivery the callback answered with success or by the partner's own
-- acknowledgement through the poll; ack_error keeps the error the partner reported for it.
--
-- delivery holds the push of one event to the partner's callback address. It is written with the
-- event when the partner has a subscription with a callback address at that moment. A relay
-- claims due pending rows under a lease (next_at moves to the end of the lease and lease names
-- the claim), and only the holder of the lease writes the outcome. A delivered or cancelled row
-- keeps its state; a dead row may be put back to pending by the portal's replay.
--
-- event_subscription holds at most one subscription per partner client, as the events document
-- allows one per client.

CREATE TABLE outbox (
    id           bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    jti          text NOT NULL UNIQUE,
    type         text NOT NULL,
    client_id    text NOT NULL,
    rid          text NOT NULL,
    rty          text NOT NULL,
    created_at   timestamptz NOT NULL,
    published_at timestamptz,
    ack_error    text
);

CREATE INDEX outbox_unpublished ON outbox (client_id, id) WHERE published_at IS NULL;

CREATE TABLE delivery (
    id          bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    outbox_id   bigint NOT NULL REFERENCES outbox (id) ON DELETE CASCADE,
    attempt     integer NOT NULL CHECK (attempt >= 0),
    state       text NOT NULL CHECK (state IN ('pending', 'delivered', 'dead', 'cancelled')),
    next_at     timestamptz NOT NULL,
    status_code integer,
    at          timestamptz NOT NULL,
    lease       text
);

CREATE INDEX delivery_due ON delivery (next_at) WHERE state = 'pending';
CREATE INDEX delivery_outbox ON delivery (outbox_id);

-- A delivered or cancelled delivery keeps its state: whatever writes the table, the state never
-- moves out of either.
CREATE FUNCTION delivery_final_state() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF OLD.state IN ('delivered', 'cancelled') AND NEW.state <> OLD.state THEN
        RAISE EXCEPTION 'delivery % is %, not %', OLD.id, OLD.state, NEW.state USING ERRCODE = 'check_violation';
    END IF;
    RETURN NEW;
END;
$$;

CREATE TRIGGER delivery_final_state BEFORE UPDATE ON delivery
    FOR EACH ROW EXECUTE FUNCTION delivery_final_state();

CREATE TABLE event_subscription (
    id           text PRIMARY KEY,
    client_id    text NOT NULL UNIQUE,
    callback_url text,
    event_types  text[],
    version      text NOT NULL,
    created_at   timestamptz NOT NULL
);
