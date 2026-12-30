-- Migration 0003 of cortex: the sync runs of the connectors that fetch (PRD-302).
--
-- source gains connector_config, the connector block of its definition (for git: url, ref,
-- paths and the name of the credential); the definitions loader writes it.
--
-- sync_run is one fetch of a source: requested by a manager's call, running once the index
-- process created the fetch Job, then posted (the Job reported every item), failed (the Job
-- reported a failure, or a count that differs from the items it posted) or timed_out (the Job
-- never reported before its deadline). At most one run of a source is open. Only a posted run
-- removes the documents of the source that the run did not see: a failed or timed-out fetch is
-- unknown, never empty.
--
-- sync_seen holds the items a run saw, one row per item: a duplicate post of the Job adds
-- nothing.

ALTER TABLE source ADD COLUMN connector_config jsonb;

CREATE TABLE sync_run (
  id uuid PRIMARY KEY,
  source_id text NOT NULL REFERENCES source ON DELETE CASCADE,
  state text NOT NULL DEFAULT 'requested' CHECK (state IN ('requested','running','posted','failed','timed_out')),
  job_name text, items int, error text, deadline timestamptz,
  created_at timestamptz NOT NULL DEFAULT now(), updated_at timestamptz NOT NULL DEFAULT now());
CREATE UNIQUE INDEX sync_run_open ON sync_run (source_id) WHERE state IN ('requested','running');

CREATE TABLE sync_seen (
  run_id uuid NOT NULL REFERENCES sync_run ON DELETE CASCADE,
  external_id text NOT NULL, sha256 text NOT NULL,
  PRIMARY KEY (run_id, external_id));

-- The query process requests a run; the index process runs it.
GRANT SELECT, INSERT ON sync_run TO cortex_query;
GRANT SELECT ON sync_seen TO cortex_query;
GRANT SELECT, INSERT, UPDATE, DELETE ON sync_run, sync_seen TO cortex_index;
