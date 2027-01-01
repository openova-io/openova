// Package recordoverlap runs the stores of the services against the document
// database they are deployed with, FerretDB on PostgreSQL, and lets changes of
// one record overlap. A stand-in in memory cannot show what this is about: how
// that database behaves when two changes meet.
//
// It is a module of its own, so that the database does not become a dependency
// of the services.
package recordoverlap

import (
	"context"
	"fmt"
	"os"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/FerretDB/FerretDB/ferretdb"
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
	ctx, cancel := context.WithCancel(context.Background())
	f, err := ferretdb.New(&ferretdb.Config{
		Listener:      ferretdb.ListenerConfig{TCP: "127.0.0.1:0"},
		Handler:       "postgresql",
		PostgreSQLURL: dsn,
	})
	if err != nil {
		fmt.Println("the document database does not start:", err)
		os.Exit(1)
	}
	ended := make(chan struct{})
	go func() {
		defer close(ended)
		_ = f.Run(ctx)
	}()
	documentsURI = f.MongoDBURI()
	if client, err = mongo.Connect(options.Client().ApplyURI(documentsURI).
		SetMonitor(&event.CommandMonitor{Started: tellTheCaller})); err != nil {
		fmt.Println("no connection to the document database:", err)
		os.Exit(1)
	}
	code := m.Run()
	cancel()
	<-ended
	os.Exit(code)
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
