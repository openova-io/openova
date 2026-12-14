-- Migration 0002 of the operations-records service: the table change_links.
--
-- A row is a change an agent proposed for an incident, as a pull request on branch
-- change/<change_id> that a person merges. The rules of each column are written in
-- internal/store/store.go (ChangeLink); the checks below repeat them.

CREATE TABLE ops.change_links (
    id               bigserial   PRIMARY KEY,
    organization     text        NOT NULL CHECK (organization <> ''),
    incident_id      text        NOT NULL,
    change_id        text        NOT NULL UNIQUE CHECK (change_id ~ '^[0-7][0-9A-HJKMNP-TV-Z]{25}$'),
    pull_request_url text        NOT NULL CHECK (pull_request_url ~ '^https://[^\s/]+(/[^\s/]+)+/pulls/[1-9][0-9]*$'),
    state            text        NOT NULL CHECK (state IN ('open', 'merged', 'closed')),
    proposed_by      text        NOT NULL CHECK (proposed_by <> ''),
    at               timestamptz NOT NULL,
    FOREIGN KEY (organization, incident_id) REFERENCES ops.incidents (organization, id)
);
CREATE INDEX change_links_by_incident ON ops.change_links (incident_id, id);
