package recordoverlap

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/FerretDB/FerretDB/ferretdb"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"

	"github.com/openova-io/openova/core/services/shared/boot"
	"github.com/openova-io/openova/core/services/tenant/store"
	"github.com/openova-io/openova/core/services/tenant/store/storetest"
)

// at is the address with another database, or another schema in front.
func at(t *testing.T, address, database, schema string) string {
	t.Helper()
	u, err := url.Parse(address)
	must(t, err)
	if database != "" {
		u.Path = "/" + database
	}
	if schema != "" {
		q := u.Query()
		q.Set("search_path", schema)
		u.RawQuery = q.Encode()
	}
	return u.String()
}

// tool runs a program of PostgreSQL. Its address is in the environment, so it
// stands in no list of processes.
func tool(t *testing.T, address, name string, args ...string) {
	t.Helper()
	cmd := exec.Command(name, args...) // #nosec G204 -- the names stand in this file
	u, err := url.Parse(at(t, address, "", ""))
	must(t, err)
	password, _ := u.User.Password()
	cmd.Env = append(os.Environ(), "PGHOST="+u.Hostname(), "PGPORT="+u.Port(), "PGUSER="+u.User.Username(), "PGPASSWORD="+password,
		"PGDATABASE="+strings.TrimPrefix(u.Path, "/"), "PGSSLMODE=disable")
	if said, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%s: %v\n%s", name, err, said)
	}
}

// restored puts a backup of the two schemas of the stage into a new database
// and returns its address.
func (s *stage) restored(backup string) string {
	s.t.Helper()
	source := os.Getenv(dsnVariable)
	admin, err := behind()
	must(s.t, err)
	defer func() { _ = admin.Close() }()
	name := fmt.Sprintf("restored_%d", time.Now().UnixNano())
	_, err = admin.Exec(`CREATE DATABASE ` + name)
	must(s.t, err)
	s.t.Cleanup(func() {
		db, err := behind()
		must(s.t, err)
		defer func() { _ = db.Close() }()
		if _, err := db.Exec(`DROP DATABASE ` + name + ` WITH (FORCE)`); err != nil {
			s.t.Errorf("drop the restored database: %v", err)
		}
	})
	address := at(s.t, source, name, "")
	tool(s.t, address, "pg_restore", "--exit-on-error", "--no-owner", "--dbname="+name, backup)
	return address
}

func (s *stage) schema() string {
	s.t.Helper()
	var name string
	must(s.t, s.db.QueryRow(`SELECT current_schema()`).Scan(&name))
	return name
}

// backup is a backup of the documents and the tables in one file.
func (s *stage) backup() string {
	s.t.Helper()
	file := filepath.Join(s.t.TempDir(), "backup")
	tool(s.t, os.Getenv(dsnVariable), "pg_dump", "--format=custom", "--file="+file, "--schema="+s.name, "--schema="+s.schema())
	return file
}

// content are the rows of every table of the two stores, as text.
func content(t *testing.T, address string, schemas ...string) map[string]string {
	t.Helper()
	db, err := sql.Open("postgres", address)
	must(t, err)
	defer func() { _ = db.Close() }()
	all := map[string]string{}
	for _, schema := range schemas {
		rows, err := db.Query(`SELECT tablename FROM pg_tables WHERE schemaname = $1`, schema)
		must(t, err)
		var tables []string
		for rows.Next() {
			var table string
			must(t, rows.Scan(&table))
			tables = append(tables, table)
		}
		must(t, rows.Err())
		for _, table := range tables {
			name, said := schema+"."+table, ""
			must(t, db.QueryRow(`SELECT coalesce(string_agg(r::text, E'\n' ORDER BY r::text), '') FROM "`+schema+`"."`+table+`" r`).Scan(&said))
			all[name] = said
		}
	}
	return all
}

// documentsAt starts a document database on the PostgreSQL database at address.
func documentsAt(t *testing.T, address string) *mongo.Client {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	f, err := ferretdb.New(&ferretdb.Config{Listener: ferretdb.ListenerConfig{TCP: "127.0.0.1:0"}, Handler: "postgresql", PostgreSQLURL: address})
	must(t, err)
	ended := make(chan struct{})
	go func() {
		defer close(ended)
		_ = f.Run(ctx)
	}()
	c, err := mongo.Connect(options.Client().ApplyURI(f.MongoDBURI()))
	must(t, err)
	t.Cleanup(func() {
		_ = c.Disconnect(context.Background())
		cancel()
		<-ended
	})
	return c
}

// A backup taken before the move, restored, is the installation before the
// move: the same records, and it moves to the same tables. A backup taken after
// it is the installation after the move: the tables are the store there, and
// the old ones refuse every write.
func TestABackupRestoredBeforeAndAfterTheMoveIsItsSource(t *testing.T) {
	s := newStage(t)
	var ids []string
	for i := range 130 {
		ids = append(ids, fmt.Sprintf("org-%d", i))
		s.organization(ids[i], 2)
	}
	s.tables()
	schema, source := s.schema(), os.Getenv(dsnVariable)
	wasBefore, before := content(t, source, s.name, schema), s.backup()
	records := s.records(s.store, ids...)
	must(t, s.move().Run(t.Context()))
	if inDocuments, inTables := s.order(s.start(s.open), "after"); inDocuments || !inTables {
		t.Fatal("the Organizations have not moved")
	}
	wasAfter, after := content(t, source, s.name, schema), s.backup()

	for name, c := range map[string]struct {
		backup string
		was    map[string]string
		moved  bool
	}{"before": {before, wasBefore, false}, "after": {after, wasAfter, true}} {
		t.Run(name, func(t *testing.T) {
			address := s.restored(c.backup)
			if is := content(t, address, s.name, schema); len(is) < 6 || !reflect.DeepEqual(is, c.was) {
				t.Fatalf("the restored database of %d tables is not its source", len(is))
			}
			open := func() (*sql.DB, error) { return sql.Open("postgres", at(t, address, "", schema)) }
			documents := documentsAt(t, address)
			start := func() *store.InUse {
				t.Helper()
				u, err := store.ChooseStore(t.Context(), documents, s.name, &sentTypes{}, endsWith(t, open), boot.Wait{})
				must(t, err)
				return u
			}
			u := start()
			if want := map[bool]string{false: store.StoreDocuments, true: store.StoreTables}[c.moved]; u.Name() != want {
				t.Errorf("a service on the restored database works on the %s, want the %s", u.Name(), want)
			}
			if got := s.records(u.Organizations(u.Events()), ids...); got != records {
				t.Error("a service on the restored database shows other records")
			}
			if c.moved {
				_, err := documents.Database(s.name).Collection("tenants").DeleteMany(t.Context(), bson.D{})
				if !store.SaysMoved(err) {
					t.Errorf("a write on the restored old store is answered with %v", err)
				}
				// The sign came along: without the restored tables nothing is copied.
				empty := storetest.Database(t)
				err = store.Move{Client: documents, Name: s.name, Tables: func() (*sql.DB, error) { return sql.Open("postgres", empty) },
					Documents: func() (*sql.DB, error) { return sql.Open("postgres", address) }, Begin: true}.Run(t.Context())
				if !errors.Is(err, store.ErrEmptyDatabase) {
					t.Errorf("the restored documents beside an empty database: the start says %v, want ErrEmptyDatabase", err)
				}
				return
			}
			must(t, store.Move{Client: documents, Name: s.name, Tables: open,
				Documents: func() (*sql.DB, error) { return sql.Open("postgres", address) }, Begin: true}.Run(t.Context()))
			u = start()
			if got := s.records(u.Organizations(u.Events()), ids...); u.Name() != store.StoreTables || got != records {
				t.Errorf("after its own move the restored installation works on the %s, or shows other records", u.Name())
			}
		})
	}
}
