// Package recordoverlap runs the stores of the services against the document
// database they are deployed with, FerretDB on PostgreSQL, and lets changes of
// one record overlap. A stand-in in memory cannot show what this is about: how
// that database behaves when two changes meet.
//
// It is a module of its own, so that the database does not become a dependency
// of the services.
//
// The database is a process of its own, built as it is deployed. Inside the
// test process the race detector makes a debug build of it, which writes down
// the stack of every document it reads: that was half of the time of all tests.
package recordoverlap

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/openova-io/openova/core/services/tenant/store/storetest"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/event"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

const (
	dsnVariable = "RECORD_OVERLAP_TEST_DSN"

	// rounds is how often each test lets the changes meet. Without the lock
	// the least frequent of these faults came in about one round of four.
	rounds = 300
)

var (
	client *mongo.Client // nil without the variable
	// documentsURI is the address of the document database.
	documentsURI string
	dbSeq        atomic.Int64
)

// onUpdate and onInsert are keys of a func() in a caller's context: it is called
// when an update, or an insert, of that caller starts on its way to the
// database, and the command waits for its end.
type (
	onUpdate struct{}
	onInsert struct{}
)

// onRead is the key of a func(context.Context, bson.Raw) in a caller's context:
// it is called with the context and the command of each read of that caller that
// starts on its way to the database.
type onRead struct{}

func tellTheCaller(ctx context.Context, e *event.CommandStartedEvent) {
	var key any
	switch e.CommandName {
	case "update":
		key = onUpdate{}
	case "insert":
		key = onInsert{}
	case "find", "aggregate":
		if f, ok := ctx.Value(onRead{}).(func(context.Context, bson.Raw)); ok {
			f(ctx, e.Command)
		}
		return
	default:
		return
	}
	if f, ok := ctx.Value(key).(func()); ok {
		f()
	}
}

func TestMain(m *testing.M) {
	if order := os.Getenv(childVariable); order != "" {
		os.Exit(rehearseAsAProcess(order))
	}
	dsn := os.Getenv(dsnVariable)
	if dsn == "" {
		os.Exit(m.Run()) // every test skips
	}
	// The store's own tests take the same PostgreSQL.
	if err := os.Setenv(storetest.DatabaseURL, dsn); err != nil {
		fmt.Println("the variable of the store's tests:", err)
		os.Exit(1)
	}
	uri, end, err := startDocumentDatabase()
	if err != nil {
		fmt.Println("the document database does not start:", err)
		os.Exit(1)
	}
	documentsURI = uri
	if client, err = mongo.Connect(options.Client().ApplyURI(documentsURI).
		SetMonitor(&event.CommandMonitor{Started: tellTheCaller})); err != nil {
		fmt.Println("no connection to the document database:", err)
		end()
		os.Exit(1)
	}
	code := m.Run()
	end()
	os.Exit(code)
}

// startDocumentDatabase builds and starts the document database and returns its
// address and what ends it. It also ends with the test process.
func startDocumentDatabase() (uri string, end func(), err error) {
	dir, err := os.MkdirTemp("", "documentdatabase")
	if err != nil {
		return "", nil, err
	}
	program := filepath.Join(dir, "documentdatabase")
	build := exec.Command("go", "build", "-race=false", "-o", program, "./documentdatabase") // #nosec G204 -- a file of this test's own folder
	if out, err := build.CombinedOutput(); err != nil {
		return "", nil, errors.Join(fmt.Errorf("go build: %w\n%s", err, out), os.RemoveAll(dir))
	}
	// Its standard input is open as long as this process lives.
	cmd := exec.Command(program) // #nosec G204 -- what was built above
	cmd.Stderr = os.Stderr
	in, inErr := cmd.StdinPipe()
	out, outErr := cmd.StdoutPipe()
	if err := errors.Join(inErr, outErr); err != nil {
		return "", nil, errors.Join(err, os.RemoveAll(dir))
	}
	if err := cmd.Start(); err != nil {
		return "", nil, errors.Join(err, os.RemoveAll(dir))
	}
	end = func() {
		if err := errors.Join(in.Close(), cmd.Wait(), os.RemoveAll(dir)); err != nil {
			fmt.Println("the end of the document database:", err)
		}
	}
	line, err := bufio.NewReader(out).ReadString('\n')
	if err != nil {
		end()
		return "", nil, fmt.Errorf("it names no address: %w", err)
	}
	return strings.TrimSpace(line), end, nil
}

// newDatabase names a database of its own for one test.
func newDatabase(t *testing.T) string {
	t.Helper()
	if client == nil {
		t.Skip(dsnVariable + " is not set")
	}
	return fmt.Sprintf("overlap%d", dbSeq.Add(1))
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// atOnce runs the changes at the same time and returns when all have ended.
func atOnce(changes ...func()) {
	var wg sync.WaitGroup
	start := make(chan struct{})
	for _, change := range changes {
		wg.Go(func() {
			<-start
			change()
		})
	}
	close(start)
	wg.Wait()
}
