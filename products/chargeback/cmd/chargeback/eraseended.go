package main

import (
	"context"
	"errors"
	"log/slog"
	"os/signal"
	"syscall"

	"github.com/openova-io/openova/products/chargeback/internal/config"
	"github.com/openova-io/openova/products/chargeback/internal/store"
)

// eraseEndedCommand is the argument with which the chart's daily job
// (chart/templates/cronjob-erase-ended.yaml) starts this program for one run
// over the records past their keeping time.
const eraseEndedCommand = "erase-ended"

// runCommand runs the subcommand args name and returns the exit code: 0 done,
// 1 failed, 2 not a command of this program or a configuration it refuses. It
// never starts the service. It returns instead of exiting, so the database
// user the run logged in as is revoked.
func runCommand(args []string) int {
	if len(args) != 1 || args[0] != eraseEndedCommand {
		slog.Error("unknown arguments; the service starts without any", "arguments", args, "commands", eraseEndedCommand)
		return 2
	}
	cfg, err := config.DatabaseFromEnv()
	if err != nil {
		slog.Error("configuration", "error", err)
		return 2
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	db, closeDB, err := openDatabase(ctx, cfg)
	if err != nil {
		slog.Error("connect to PostgreSQL", "error", err)
		return 1
	}
	defer closeDB()
	return eraseEnded(ctx, store.New(db))
}

// eraseEnded deletes once the records an erasure kept and whose keeping time
// is over (BSS-639), and returns the exit code of the run. The schema is the
// service's to migrate, not this run's.
func eraseEnded(ctx context.Context, st interface {
	DeleteEndedRecords(ctx context.Context) ([]store.EndedRecords, error)
	ErasuresWithoutEndDay(ctx context.Context) (int64, error)
}) int {
	deleted, err := st.DeleteEndedRecords(ctx)
	var total int64
	for _, d := range deleted {
		total += d.Count
		slog.Info("records deleted after their keeping time", "erasure_id", d.ErasureID, "what", d.What, "count", d.Count)
	}
	// An erasure from before the daily run names a day in its report, and
	// nothing goes on it: a person has to know.
	older, olderErr := st.ErasuresWithoutEndDay(ctx)
	if older > 0 {
		slog.Warn("erasures answered before the daily run existed: their records do not go by themselves on the day their report names", "erasures", older)
	}
	if err = errors.Join(err, olderErr); err != nil {
		slog.Error("some records past their keeping time could not be deleted; the next run tries again", "deleted", total, "error", err)
		return 1
	}
	slog.Info("daily run over the records past their keeping time", "deleted", total)
	return 0
}
