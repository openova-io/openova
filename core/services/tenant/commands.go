package main

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"syscall"

	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"

	"github.com/openova-io/openova/core/services/shared/boot"
	"github.com/openova-io/openova/core/services/tenant/store"
)

// The image holds two short programs beside the service (docs/adr/0049). Both
// read the configuration of the service and that of the PostgreSQL database
// behind the documents, which the service itself is not given.
const (
	// moveOrganizations runs before each start of the service (chart:
	// organization.yaml, the init container).
	moveOrganizations = "move-organizations"
	// eraseOldDocuments runs every hour (chart:
	// organizations-erase-old-documents.yaml).
	eraseOldDocuments = "erase-old-documents"
)

// runCommand runs one of them and returns its exit code.
func runCommand(args []string) int {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer stop()
	var err error
	switch {
	case len(args) == 1 && args[0] == moveOrganizations:
		err = move(ctx)
	case len(args) == 1 && args[0] == eraseOldDocuments:
		var gone store.Erased
		gone, err = store.OldDocuments{Name: documentsName(), Tables: organizationsDatabase(), Documents: documentsDatabase().Open}.Erase(ctx)
		if err == nil {
			slog.Info("the old documents of ended organizations are erased", "organizations", gone.Organizations, "members", gone.Members)
		}
	default:
		err = fmt.Errorf("unknown command %q: this image knows %s and %s, and without one it is the service", args, moveOrganizations, eraseOldDocuments)
	}
	if err != nil {
		slog.Error("the command failed", "command", args, "error", err)
		return 1
	}
	return 0
}

func move(ctx context.Context) error {
	begin := os.Getenv("ORGANIZATIONS_MOVE")
	if begin != "true" && begin != "false" {
		return fmt.Errorf("ORGANIZATIONS_MOVE is %q, want true or false", begin)
	}
	client, err := mongo.Connect(options.Client().ApplyURI(documentsURI()))
	if err != nil {
		return err
	}
	defer func() { _ = client.Disconnect(context.WithoutCancel(ctx)) }()
	return store.Move{Client: client, Name: documentsName(), Tables: organizationsDatabase(), Documents: documentsDatabase().Open,
		Begin: begin == "true", Wait: boot.DefaultWait}.Run(ctx)
}

func documentsURI() string  { return getEnv("MONGODB_URI", "mongodb://ferretdb:27017") }
func documentsName() string { return getEnv("MONGODB_DB", "tenants") }

// organizationsDatabase opens the database that the Organizations move into, nil
// when the chart gives the service none (chart: organization.yaml volume
// organizations-db). A part of it is not none: it opens nothing, and the service
// does not start.
func organizationsDatabase() func() (*sql.DB, error) {
	d := databaseFromEnv("ORGANIZATIONS_DB_")
	if d.Host == "" && d.Name == "" && d.CredentialDir == "" {
		return nil
	}
	return d.Open
}

// documentsDatabase is the PostgreSQL database in which the document database
// keeps its collections.
func documentsDatabase() store.Database { return databaseFromEnv("DOCUMENTS_DB_") }

func databaseFromEnv(prefix string) store.Database {
	return store.Database{
		Host:          os.Getenv(prefix + "HOST"),
		Port:          getEnv(prefix+"PORT", "5432"),
		Name:          os.Getenv(prefix + "NAME"),
		CredentialDir: os.Getenv(prefix + "CREDENTIAL_DIR"),
		SSLMode:       os.Getenv(prefix + "SSLMODE"),
	}
}
