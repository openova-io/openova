package db

import (
	"context"
	"database/sql"
	"time"

	_ "github.com/lib/pq"

	"github.com/openova-io/openova/core/services/shared/boot"
)

// ConnectPostgres opens a PostgreSQL connection, configures the pool, and pings.
func ConnectPostgres(dsn string) (*sql.DB, error) {
	return openPostgres(context.Background(), dsn)
}

// ConnectPostgresWaiting is ConnectPostgres for a service that starts while the
// database may be away: it tries again on the bounded back-off of w.
func ConnectPostgresWaiting(ctx context.Context, dsn string, w boot.Wait) (*sql.DB, error) {
	return boot.Until(ctx, w, "PostgreSQL", func(ctx context.Context) (*sql.DB, error) { return openPostgres(ctx, dsn) })
}

func openPostgres(ctx context.Context, dsn string) (*sql.DB, error) {
	db, err := sql.Open("postgres", dsn)
	if err != nil {
		return nil, err
	}

	db.SetMaxOpenConns(20)
	db.SetMaxIdleConns(5)
	db.SetConnMaxLifetime(5 * time.Minute)

	if err := db.PingContext(ctx); err != nil {
		db.Close()
		return nil, err
	}

	return db, nil
}
