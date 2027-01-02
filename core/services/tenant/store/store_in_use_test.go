package store

import (
	"context"
	"database/sql"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"

	"github.com/openova-io/openova/core/services/shared/boot"
)

// sixTries is a start that asks a store connects times.
var sixTries = boot.Wait{First: time.Millisecond, Longest: time.Millisecond, Budget: (connects - 1) * time.Millisecond}

// A database that is configured and gives no answer ends the start: without the
// marker nobody knows which store is true.
func TestTheServiceDoesNotGuessItsStore(t *testing.T) {
	login := t.TempDir()
	for _, name := range []string{"username", "password"} {
		if err := os.WriteFile(filepath.Join(login, name), []byte("quoted"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for name, c := range map[string]struct {
		open  func() (*sql.DB, error)
		tries int
	}{
		"nobody answers":        {Database{Host: "127.0.0.1", Port: "1", Name: "db", CredentialDir: login}.Open, connects},
		"no login is here":      {Database{Host: "127.0.0.1", Port: "1", Name: "db", CredentialDir: login + "/none"}.Open, connects},
		"configured in part":    {Database{Host: "127.0.0.1", Port: "1", CredentialDir: login}.Open, 1},
		"the marker is strange": {func() (*sql.DB, error) { return nil, errUnknownMarker }, 1},
		"the tables are gone":   {func() (*sql.DB, error) { return nil, errTablesGone }, 1},
	} {
		t.Run(name, func(t *testing.T) {
			tried := 0
			u, err := ChooseStore(t.Context(), noDocuments(t), "tenants", nil, func() (*sql.DB, error) { tried++; return c.open() }, sixTries)
			if u != nil || err == nil || !strings.Contains(err.Error(), "does not guess") || strings.Contains(err.Error(), "quoted") {
				t.Errorf("the choice is %+v, %v", u, err)
			}
			if tried != c.tries {
				t.Errorf("asked %d times, want %d", tried, c.tries)
			}
		})
	}
}

// Without a database there is nothing to ask: the documents are the store, and
// what ends the start is that they do not answer.
func TestWithoutADatabaseTheDocumentsAreTheStore(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()
	u, err := ChooseStore(ctx, noDocuments(t), "tenants", nil, nil, boot.DefaultWait)
	if u != nil || err == nil || strings.Contains(err.Error(), "does not guess") {
		t.Errorf("the choice is %+v, %v", u, err)
	}
}

// The document store may come up after the service: the start asks it again until
// its wait is spent.
func TestTheStartWaitsForTheDocuments(t *testing.T) {
	client, err := mongo.Connect(options.Client().ApplyURI("mongodb://127.0.0.1:1").SetServerSelectionTimeout(10 * time.Millisecond))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Disconnect(context.Background()) })
	u, err := ChooseStore(t.Context(), client, "tenants", nil, nil, sixTries)
	if u != nil || err == nil || !strings.Contains(err.Error(), "MongoDB: not reached after 6 attempts") {
		t.Errorf("the choice is %+v, %v", u, err)
	}
}

// The login of the database is changed while the service runs, and each new
// connection takes the one that is there.
func TestEachConnectionReadsTheLogin(t *testing.T) {
	login := t.TempDir()
	db, err := Database{Host: "127.0.0.1", Port: "1", Name: "db", CredentialDir: login}.Open()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	if err := db.PingContext(t.Context()); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("without a login: %v", err)
	}
	for _, name := range []string{"username", "password"} {
		if err := os.WriteFile(filepath.Join(login, name), []byte("a:b/c?d\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.PingContext(t.Context()); err == nil || errors.Is(err, os.ErrNotExist) || !strings.Contains(err.Error(), "refused") {
		t.Errorf("with a login nobody is asked: %v", err)
	}
}

// A login that may see no schema finds no marker there. That is no "no".
func TestALoginThatSeesNoSchemaIsNoAnswer(t *testing.T) {
	base := os.Getenv("ORGANIZATIONS_TEST_PG_URL") // storetest.DatabaseURL
	if base == "" {
		t.Skip("ORGANIZATIONS_TEST_PG_URL is not set")
	}
	address, err := url.Parse(base)
	if err != nil {
		t.Fatal(err)
	}
	q := address.Query()
	q.Set("search_path", "no_such_schema")
	address.RawQuery = q.Encode()
	u, err := ChooseStore(t.Context(), noDocuments(t), "tenants", nil, func() (*sql.DB, error) { return sql.Open("postgres", address.String()) }, sixTries)
	if u != nil || err == nil || !strings.Contains(err.Error(), "does not guess") || !strings.Contains(err.Error(), "sees no schema") {
		t.Errorf("the choice is %+v, %v", u, err)
	}
}
