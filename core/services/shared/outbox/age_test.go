package outbox

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

const (
	repository = "../../../../"
	queryFile  = repository + "platform/postgres/chart/files/event-outbox-queries.yaml"
	ruleFile   = repository + "clusters/_template/sovereign-region/observability/event-outbox.yaml"
)

// exporterQuery reads one text block of the query file the database's metrics
// exporter is given.
func exporterQuery(t *testing.T, key string) string {
	t.Helper()
	data, err := os.ReadFile(queryFile)
	if err != nil {
		t.Fatal(err)
	}
	_, rest, found := strings.Cut(string(data), "\n  "+key+": |\n")
	if !found {
		t.Fatalf("%s holds no %s", queryFile, key)
	}
	var b strings.Builder
	for _, line := range strings.SplitAfter(rest, "\n") {
		if !strings.HasPrefix(line, "    ") {
			break
		}
		b.WriteString(line)
	}
	return b.String()
}

// alertThreshold is the age in seconds above which the platform's rule fires.
func alertThreshold(t *testing.T) float64 {
	t.Helper()
	data, err := os.ReadFile(ruleFile)
	if err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile(`"expr": "[^"]*cnpg_outbox_oldest_unsent_age_seconds\) > ([0-9]+)"`).FindSubmatch(data)
	if m == nil {
		t.Fatalf("%s compares no age", ruleFile)
	}
	seconds, err := strconv.ParseFloat(string(m[1]), 64)
	if err != nil {
		t.Fatal(err)
	}
	return seconds
}

// asExporter runs f the way the exporter reads: read only, as pg_monitor.
func asExporter(t *testing.T, db *sql.DB, f func(tx *sql.Tx)) {
	t.Helper()
	// The tests lie in a schema of their own, a service's table in public.
	if _, err := db.Exec(`DO $$ BEGIN EXECUTE format('GRANT USAGE ON SCHEMA %I TO pg_monitor', current_schema()); END $$`); err != nil {
		t.Fatal(err)
	}
	tx, err := db.BeginTx(context.Background(), &sql.TxOptions{ReadOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.Exec(`SET LOCAL ROLE pg_monitor`); err != nil {
		t.Fatal(err)
	}
	f(tx)
}

// oldestUnsent is what the exporter reports.
func oldestUnsent(t *testing.T, db *sql.DB) (subject string, age float64) {
	t.Helper()
	asExporter(t, db, func(tx *sql.Tx) {
		var collected sql.NullBool
		if err := tx.QueryRow(exporterQuery(t, "predicate_query")).Scan(&collected); err != nil {
			t.Fatal(err)
		}
		if !collected.Bool {
			t.Fatal("the exporter does not collect the age")
		}
		var datname string
		if err := tx.QueryRow(exporterQuery(t, "query")).Scan(&datname, &subject, &age); err != nil {
			t.Fatal(err)
		}
		if datname == "" {
			t.Error("the database has no name")
		}
	})
	return subject, age
}

// TestAgeOfTheOldestUnsentEvent: with a broker that refuses, the age grows past
// the threshold of the alert and names the event at the head of the queue; with
// the events gone it is zero.
func TestAgeOfTheOldestUnsentEvent(t *testing.T) {
	threshold := alertThreshold(t)
	db, _ := database(t)
	if subject, age := oldestUnsent(t, db); subject != "" || age != 0 {
		t.Errorf("an empty outbox reports %q, %v s", subject, age)
	}
	inTx(t, db, func(tx *sql.Tx) (string, error) {
		return InsertForOrganizationTx(context.Background(), tx, tenantCreated, "org-1", []byte(`{}`))
	})
	credit(t, db, 2)
	b := &broker{before: func(context.Context, string) error { return errors.New("no responders") }}
	relay := &Relay{Store: NewTable(db), Publisher: b}
	if _, err := relay.Sweep(context.Background()); err == nil {
		t.Fatal("the broker took an event")
	}
	subject, young := oldestUnsent(t, db)
	if subject != tenantCreated || young <= 0 || young >= threshold {
		t.Errorf("just written: %q, %v s, want %q below %v s", subject, young, tenantCreated, threshold)
	}
	// The time passes for every row alike.
	if _, err := db.Exec(`UPDATE event_outbox SET created_at = created_at - interval '6 minutes'`); err != nil {
		t.Fatal(err)
	}
	if subject, age := oldestUnsent(t, db); subject != tenantCreated || age <= threshold {
		t.Errorf("after six minutes: %q, %v s, want %q above %v s", subject, age, tenantCreated, threshold)
	}
	b.before = nil
	if _, err := relay.Sweep(context.Background()); err != nil {
		t.Fatal(err)
	}
	if subject, age := oldestUnsent(t, db); subject != "" || age != 0 {
		t.Errorf("after every event left: %q, %v s, want none", subject, age)
	}
}

// TestExporterReadsNoPayload: the right of the exporter ends at the four columns
// of its query.
func TestExporterReadsNoPayload(t *testing.T) {
	db, _ := database(t)
	inTx(t, db, func(tx *sql.Tx) (string, error) {
		return InsertTx(context.Background(), tx, walletCredited, json.RawMessage(`{"n":1}`))
	})
	for _, column := range []string{"payload", "last_error", "ce_subject"} {
		asExporter(t, db, func(tx *sql.Tx) {
			var v string
			if err := tx.QueryRow(`SELECT ` + column + ` FROM event_outbox`).Scan(&v); err == nil || !strings.Contains(err.Error(), "permission denied") {
				t.Errorf("%s: %v, want a refusal", column, err)
			}
		})
	}
}

// TestNoOutboxNoError: before the table is there the exporter collects nothing.
func TestNoOutboxNoError(t *testing.T) {
	db, _ := database(t)
	if _, err := db.Exec(`DROP TABLE event_outbox`); err != nil {
		t.Fatal(err)
	}
	asExporter(t, db, func(tx *sql.Tx) {
		var collected sql.NullBool
		if err := tx.QueryRow(exporterQuery(t, "predicate_query")).Scan(&collected); err != nil || collected.Bool {
			t.Errorf("collected %v, error %v, want neither", collected, err)
		}
	})
}
