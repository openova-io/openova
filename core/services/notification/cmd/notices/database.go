package main

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/lib/pq"
)

// address is the database's address with the login of now. The password is
// replaced while the service runs, so every new connection asks again. An error
// never repeats the address.
func (d databaseConfig) address() (string, error) {
	if d.CredentialsDir == "" {
		return d.URL, nil
	}
	u, err := url.Parse(d.URL)
	if err != nil {
		return "", errors.New("the database address cannot be read")
	}
	login := map[string]string{"username": "", "password": ""}
	for name := range login {
		raw, err := os.ReadFile(filepath.Clean(filepath.Join(d.CredentialsDir, name)))
		if err != nil {
			return "", errors.New("the database login has no readable file " + name)
		}
		if login[name] = strings.TrimSpace(string(raw)); login[name] == "" {
			return "", errors.New("the database login has an empty file " + name)
		}
	}
	u.User = url.UserPassword(login["username"], login["password"])
	return u.String(), nil
}

// Connect opens one connection of the pool.
func (d databaseConfig) Connect(ctx context.Context) (driver.Conn, error) {
	dsn, err := d.address()
	if err != nil {
		return nil, err
	}
	c, err := pq.NewConnector(dsn)
	if err != nil {
		return nil, errors.New("the database address cannot be read")
	}
	return c.Connect(ctx)
}

// Driver is the driver of the connections.
func (databaseConfig) Driver() driver.Driver { return &pq.Driver{} }

// openDatabase returns the pool, whose connections live for five minutes at
// most: none outlives a replaced password by more.
func openDatabase(ctx context.Context, d databaseConfig) (*sql.DB, error) {
	if _, err := d.address(); err != nil {
		return nil, err
	}
	pool := sql.OpenDB(d)
	pool.SetMaxOpenConns(20)
	pool.SetMaxIdleConns(5)
	pool.SetConnMaxLifetime(5 * time.Minute)
	if err := pool.PingContext(ctx); err != nil {
		_ = pool.Close()
		// The driver's text can repeat a part of the address.
		return nil, errors.New("the database does not answer")
	}
	return pool, nil
}
