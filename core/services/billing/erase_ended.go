package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"

	"github.com/openova-io/openova/core/services/billing/store"
	"github.com/openova-io/openova/core/services/shared/db"
)

// eraseEndedCommand is the argument with which the platform's daily job
// (products/catalyst/chart/templates/org-services/billing-erase-ended.yaml)
// starts this program for one run over the records past their keeping time.
const eraseEndedCommand = "erase-ended"

// runCommand runs the subcommand args name and returns the exit code: 0 done,
// 1 failed, 2 not a command of this program. It never starts the service.
func runCommand(args []string, databaseURL string) int {
	if len(args) != 1 || args[0] != eraseEndedCommand {
		slog.Error("unknown arguments; the service starts without any", "arguments", args, "commands", eraseEndedCommand)
		return 2
	}
	if dir := os.Getenv("DATABASE_LOGIN_DIR"); dir != "" {
		var err error
		if databaseURL, err = withLogin(databaseURL, dir); err != nil {
			slog.Error("read the database login", "error", err)
			return 1
		}
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	pg, err := db.ConnectPostgres(databaseURL)
	if err != nil {
		slog.Error("connect to PostgreSQL", "error", err)
		return 1
	}
	defer func() { _ = pg.Close() }()
	return eraseEnded(ctx, store.New(pg))
}

// withLogin returns databaseURL with the login of the mounted files username
// and password of dir. An error never holds a value.
func withLogin(databaseURL, dir string) (string, error) {
	u, err := url.Parse(databaseURL)
	if err != nil || u.User != nil {
		return "", errors.New("DATABASE_URL must be an address without a login when DATABASE_LOGIN_DIR is set")
	}
	var login [2]string
	for i, key := range []string{"username", "password"} {
		raw, err := os.ReadFile(filepath.Join(dir, key)) //nolint:gosec // G304: the mounted directory of the login and a fixed key
		if err != nil {
			return "", err
		}
		if len(raw) == 0 {
			return "", fmt.Errorf("%s is empty", key)
		}
		login[i] = string(raw)
	}
	u.User = url.UserPassword(login[0], login[1])
	return u.String(), nil
}

// eraseEnded deletes once the records an erasure kept and whose keeping time
// is over (BSS-639), and returns the exit code of the run. The schema is the
// service's to migrate, not this run's.
func eraseEnded(ctx context.Context, st interface {
	DeleteEndedRecords(ctx context.Context) ([]store.EndedRecords, error)
}) int {
	deleted, err := st.DeleteEndedRecords(ctx)
	var total int64
	for _, d := range deleted {
		total += d.Count
		slog.Info("records deleted after their keeping time", "erasure_id", d.ErasureID, "what", d.What, "count", d.Count)
	}
	if err != nil {
		slog.Error("some records past their keeping time could not be deleted; the next run tries again", "deleted", total, "error", err)
		return 1
	}
	slog.Info("daily run over the records past their keeping time", "deleted", total)
	return 0
}
