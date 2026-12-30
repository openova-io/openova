-- Migration 0005 of the open-banking product: an acknowledged event is never pushed again.
--
-- A partner that acknowledges an event by poll has it, so the acknowledgement cancels the event's
-- dead delivery as well as its pending one, and the portal's replay of a dead delivery cannot push
-- it again. The dead deliveries of events acknowledged before this migration are cancelled here.
-- The error a partner reported for an event was written and read by nothing: its column goes.

UPDATE delivery SET state = 'cancelled', at = now(), lease = NULL
WHERE state = 'dead' AND outbox_id IN (SELECT id FROM outbox WHERE published_at IS NOT NULL);

ALTER TABLE outbox DROP COLUMN ack_error;
