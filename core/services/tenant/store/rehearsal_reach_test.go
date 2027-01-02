package store

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

// noDocuments is a client that nobody answers; it dials only when it is used.
func noDocuments(t *testing.T) *mongo.Client {
	t.Helper()
	client, err := mongo.Connect(options.Client().ApplyURI("mongodb://127.0.0.1:1"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Disconnect(context.Background()) })
	return client
}

func TestWithoutADatabaseNothingIsRehearsed(t *testing.T) {
	r := NewRehearsal(noDocuments(t), "tenants", nil)
	before := r.Report()
	r.Run(t.Context())
	after := r.Report()
	if after.Result != RehearsalNotRun || after.Reason != before.Reason || !strings.Contains(after.Reason, "no database") || after.StartedAt != nil {
		t.Errorf("the report is %+v", after)
	}
}

// A database that is not there ends the rehearsal after its attempts, and the
// report says so without a word of the error.
func TestADatabaseThatIsNotReached(t *testing.T) {
	login := t.TempDir()
	for _, name := range []string{"username", "password"} {
		if err := os.WriteFile(filepath.Join(login, name), []byte("quoted"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for name, open := range map[string]func() (*sql.DB, error){
		"nobody answers":   Database{Host: "127.0.0.1", Port: "1", Name: "quoted", CredentialDir: login}.Open,
		"no login is here": Database{Host: "127.0.0.1", Port: "1", Name: "quoted", CredentialDir: login + "/quoted"}.Open,
		"it cannot be opened": func() (*sql.DB, error) {
			return nil, errors.New("quoted")
		},
	} {
		t.Run(name, func(t *testing.T) {
			tried := 0
			r := NewRehearsal(noDocuments(t), "tenants", func() (*sql.DB, error) { tried++; return open() })
			r.pause = time.Millisecond
			r.Run(t.Context())
			report := r.Report()
			if report.Result != RehearsalNotFinished || !strings.Contains(report.Reason, "was not reached") ||
				strings.Contains(report.Reason, "quoted") || report.EndedAt == nil {
				t.Errorf("the report is %+v", report)
			}
			if tried != connects {
				t.Errorf("tried %d times, want %d", tried, connects)
			}
		})
	}
}

// The end of its time ends the wait for the database at once.
func TestTheWaitForTheDatabaseEndsWithItsTime(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	r := NewRehearsal(noDocuments(t), "tenants", func() (*sql.DB, error) { cancel(); return nil, errors.New("not yet") })
	r.pause = time.Hour
	over := make(chan struct{})
	go func() { defer close(over); r.Run(ctx) }()
	select {
	case <-over:
	case <-time.After(10 * time.Second):
		t.Fatal("the rehearsal goes on after its time")
	}
	if report := r.Report(); report.Result != RehearsalNotFinished {
		t.Errorf("the report is %+v", report)
	}
}

// A fault of the program itself ends the rehearsal and not the service.
func TestAFaultOfTheRehearsalStaysInIt(t *testing.T) {
	r := NewRehearsal(noDocuments(t), "tenants", func() (*sql.DB, error) { panic("quoted") })
	r.Run(t.Context())
	if report := r.Report(); report.Result != RehearsalNotFinished || report.EndedAt == nil || strings.Contains(report.Reason, "quoted") {
		t.Errorf("the report is %+v", report)
	}
}
