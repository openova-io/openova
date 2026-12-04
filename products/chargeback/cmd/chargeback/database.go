package main

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"time"

	"github.com/openova-io/openova/products/chargeback/internal/baocreds"
	"github.com/openova-io/openova/products/chargeback/internal/config"
	"github.com/openova-io/openova/products/chargeback/internal/store"
)

// credentialsWait bounds the wait for the first database user: on a fresh
// install the chart's binder Job writes the OpenBao role once the database's
// primary instance runs, and the engine starts before that.
const credentialsWait = 15 * time.Minute

// openDatabase opens the pool and returns the function that closes it. With
// DATABASE_OPENBAO_ROLE set (the chart, SEC-300) every connection logs in as a
// user that OpenBao issues for that role, and DATABASE_URL names only the
// server and the database (config.FromEnv refuses one with credentials); the
// close revokes the users. Without it DATABASE_URL carries its own credentials:
// a run off a Sovereign.
func openDatabase(ctx context.Context, cfg config.Config) (*sql.DB, func(), error) {
	if cfg.DatabaseOpenBaoRole == "" {
		dbCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
		defer cancel()
		db, err := store.Open(dbCtx, cfg.DatabaseURL)
		if err != nil {
			return nil, nil, err
		}
		return db, func() { _ = db.Close() }, nil
	}
	src, err := waitForCredentials(ctx, baocreds.Config{DBRole: cfg.DatabaseOpenBaoRole})
	if err != nil {
		return nil, nil, err
	}
	revoke := func() {
		c, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := src.Close(c); err != nil {
			slog.Warn("revoke the database users", "error", err)
		}
	}
	conn, err := src.Connector(cfg.DatabaseURL)
	if err != nil {
		revoke()
		return nil, nil, err
	}
	dbCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	db, err := store.OpenDB(dbCtx, conn, src.ConnLifetime())
	if err != nil {
		revoke()
		return nil, nil, err
	}
	return db, func() { _ = db.Close(); revoke() }, nil
}

// waitForCredentials logs in and reads the first user, trying again every 10
// seconds for at most credentialsWait.
func waitForCredentials(ctx context.Context, cfg baocreds.Config) (*baocreds.Source, error) {
	ctx, cancel := context.WithTimeout(ctx, credentialsWait)
	defer cancel()
	for {
		src, err := baocreds.New(ctx, cfg)
		if err == nil {
			c, _ := src.Current(ctx)
			slog.Info("database user issued by OpenBao", "role", cfg.DBRole, "user", c.Username, "lease_ends", c.Expires, "connection_lifetime", src.ConnLifetime().String())
			return src, nil
		}
		slog.Warn("waiting for a database user of OpenBao", "role", cfg.DBRole, "error", err)
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("no database user of OpenBao role %s within %s: %w", cfg.DBRole, credentialsWait, err)
		case <-time.After(10 * time.Second):
		}
	}
}
