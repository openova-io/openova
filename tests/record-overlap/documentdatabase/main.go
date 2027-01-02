// Command documentdatabase is the document database of the tests beside it, on
// the PostgreSQL that the variable RECORD_OVERLAP_TEST_DSN names. It prints its
// address and ends when its standard input does: when the tests end, however
// they end.
package main

import (
	"context"
	"fmt"
	"io"
	"os"

	"github.com/FerretDB/FerretDB/ferretdb"
)

func main() {
	f, err := ferretdb.New(&ferretdb.Config{
		Listener:      ferretdb.ListenerConfig{TCP: "127.0.0.1:0"},
		Handler:       "postgresql",
		PostgreSQLURL: os.Getenv("RECORD_OVERLAP_TEST_DSN"),
	})
	if err != nil {
		fmt.Fprintln(os.Stderr, "the document database does not start:", err)
		os.Exit(1)
	}
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		defer cancel()
		fmt.Println(f.MongoDBURI()) // waits until the database listens
		_, _ = io.Copy(io.Discard, os.Stdin)
	}()
	if err := f.Run(ctx); err != nil {
		fmt.Fprintln(os.Stderr, "the document database ended:", err)
		os.Exit(1)
	}
}
