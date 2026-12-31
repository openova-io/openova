package main

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"os"
	"os/exec"
	"strings"
	"testing"

	"github.com/openova-io/openova/products/chargeback/internal/store"
	"github.com/openova-io/openova/products/chargeback/internal/testdb"
)

type endedStore struct {
	runs          int
	err, olderErr error
}

func (s *endedStore) DeleteEndedRecords(context.Context) ([]store.EndedRecords, error) {
	s.runs++
	return []store.EndedRecords{{ErasureID: "e", What: "payments", Count: 2}, {ErasureID: "e", What: "invoices", Count: 1}}, s.err
}

func (s *endedStore) ErasuresWithoutEndDay(context.Context) (int64, error) { return 1, s.olderErr }

func logged(t *testing.T) *bytes.Buffer {
	t.Helper()
	var out bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&out, nil)))
	t.Cleanup(func() { slog.SetDefault(old) })
	return &out
}

// TestEraseEnded_OneRunAndItsExitCode: one call is one run; the log says how
// many records went and how many older erasures have no end day, also of a run
// that failed in part, and only a failed run ends with an error.
func TestEraseEnded_OneRunAndItsExitCode(t *testing.T) {
	const failed = `could not be deleted; the next run tries again" deleted=3 error=`
	for _, tc := range []struct {
		err, olderErr error
		code          int
		line          string
	}{
		{nil, nil, 0, `msg="daily run over the records past their keeping time" deleted=3`},
		{errors.New("one erasure failed"), nil, 1, failed + `"one erasure failed"`},
		{nil, errors.New("not counted"), 1, failed + `"not counted"`},
	} {
		out, st := logged(t), &endedStore{err: tc.err, olderErr: tc.olderErr}
		if code := eraseEnded(context.Background(), st); code != tc.code || st.runs != 1 {
			t.Errorf("errors %v, %v: exit code %d after %d runs, want %d after 1", tc.err, tc.olderErr, code, st.runs, tc.code)
		}
		for _, line := range []string{tc.line, `erasure_id=e what=payments count=2`, `erasure_id=e what=invoices count=1`, `their report names" erasures=1`} {
			if !strings.Contains(out.String(), line) {
				t.Errorf("errors %v, %v: the log lacks %s:\n%s", tc.err, tc.olderErr, line, out)
			}
		}
	}
}

// TestRunCommand_RefusesWhatItDoesNotKnow: an argument the program does not
// know must not start a second service, and a database address with a
// credential beside the OpenBao role is refused as at the service's start.
func TestRunCommand_RefusesWhatItDoesNotKnow(t *testing.T) {
	logged(t)
	for _, args := range [][]string{{"serve"}, {"erase-ended", "now"}, {""}} {
		if code := runCommand(args); code != 2 {
			t.Errorf("%q: exit code %d, want 2", args, code)
		}
	}
	t.Setenv("DATABASE_URL", "postgres://somebody@127.0.0.1:1/none")
	t.Setenv("DATABASE_OPENBAO_ROLE", "a.role")
	if code := runCommand([]string{eraseEndedCommand}); code != 2 {
		t.Errorf("an address with a user beside the role: exit code %d, want 2", code)
	}
}

// TestRunCommand_EraseEnded runs the command against a real PostgreSQL with
// the job's environment alone: no endpoint of the cloud and no master key.
func TestRunCommand_EraseEnded(t *testing.T) {
	st := testdb.Open(t)
	t.Setenv("DATABASE_OPENBAO_ROLE", "")
	t.Setenv("CLOUD_API_ENDPOINT_TEMPLATE", "")
	t.Setenv("APP_ENCRYPTION_KEY", "")
	t.Setenv("DATABASE_URL", os.Getenv(testdb.EnvVar))
	// A closed customer whose one payment is past its keeping time, and an
	// erasure answered before the daily run existed.
	const customer = "0a000000-0000-4000-8000-00000000000a"
	for _, q := range []string{
		`INSERT INTO customers (id, slug, name, admin_email, kind, status, closed_at) VALUES ('` + customer + `', 'closed', 'closed', '', 'organization', 'active', now())`,
		`INSERT INTO payments (customer_id, amount, paid_at, reference) VALUES ('` + customer + `', 5, now() - interval '3 years', 'r')`,
		`INSERT INTO erasures (id, answer, keep_months, customers) VALUES ('ended', '{}', 12, ARRAY['` + customer + `']::uuid[])`,
		`INSERT INTO erasures (id, answer) VALUES ('older', '{"kept": [{"until": "2030-01-01"}]}')`,
	} {
		if _, err := st.DB().Exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	out := logged(t)
	for i, want := range []string{"erasure_id=ended what=payments count=1", "deleted=0"} {
		out.Reset()
		if code := runCommand([]string{eraseEndedCommand}); code != 0 || !strings.Contains(out.String(), "erasures=1") || !strings.Contains(out.String(), want) {
			t.Fatalf("run %d: exit code %d, want 0 with one older erasure and %s:\n%s", i+1, code, want, out)
		}
	}
	var left int
	if err := st.DB().QueryRow(`SELECT count(*) FROM payments`).Scan(&left); err != nil || left != 0 {
		t.Errorf("%d payments left (%v), want 0", left, err)
	}
	t.Setenv("DATABASE_URL", "postgres://nobody@127.0.0.1:1/none?sslmode=disable&connect_timeout=2")
	if code := runCommand([]string{eraseEndedCommand}); code != 1 {
		t.Errorf("without a database: exit code %d, want 1", code)
	}
}

// TestMain_ReadsItsArguments starts main itself in a process of its own: it
// takes the arguments before anything of the service starts.
func TestMain_ReadsItsArguments(t *testing.T) {
	if os.Getenv("RUN_MAIN") == "1" {
		os.Args = []string{os.Args[0], "no-such-command"}
		main()
		return
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestMain_ReadsItsArguments$") //nolint:gosec // G204: the test binary itself
	cmd.Env = append(os.Environ(), "RUN_MAIN=1", "DATABASE_URL=postgres://nobody@127.0.0.1:1/none?sslmode=disable&connect_timeout=2")
	out, _ := cmd.CombinedOutput()
	if code := cmd.ProcessState.ExitCode(); code != 2 || !strings.Contains(string(out), "unknown arguments") {
		t.Errorf("main with an unknown argument: exit code %d, want 2:\n%s", code, out)
	}
}
