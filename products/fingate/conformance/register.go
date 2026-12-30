package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/openova-io/openova/products/fingate/internal/registrar"
)

// registerCommand writes the run's client rows into the registrar's table, active and ready,
// as the registrar does once Keycloak holds the clients. fingate-api admits a client only by
// such a row.
func registerCommand(ctx context.Context, args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("register", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	out := fs.String("out", "", "the folder setup wrote")
	dbFile := fs.String("database-url-file", "", "the file holding the registrar database's URL")
	if err := fs.Parse(args); err != nil || *out == "" || *dbFile == "" || fs.NArg() > 0 {
		return fmt.Errorf("%w: register needs --out and --database-url-file", errUsage)
	}
	raw, err := os.ReadFile(filepath.Clean(filepath.Join(*out, "clients.json")))
	if err != nil {
		return err
	}
	var rows []clientRow
	if err := json.Unmarshal(raw, &rows); err != nil {
		return fmt.Errorf("clients.json: %w", err)
	}
	if len(rows) == 0 {
		return errors.New("clients.json holds no client")
	}
	dbURL, err := os.ReadFile(filepath.Clean(*dbFile))
	if err != nil {
		return err
	}
	store, err := registrar.Open(ctx, strings.TrimSpace(string(dbURL)), time.Now)
	if err != nil {
		return err
	}
	defer store.Close()
	for _, r := range rows {
		err := store.Client(ctx, r.ClientID, func(c registrar.ClientRow) registrar.ClientRow {
			c.PartnerID, c.ApplicationID = r.PartnerID, r.ApplicationID
			c.RedirectURIs, c.Thumbprint = r.RedirectURIs, r.Thumbprint
			c.Desired, c.State, c.Message = registrar.StateActive, "ready", "registered by the conformance run"
			return c
		})
		if err != nil {
			return fmt.Errorf("client %s: %w", r.ClientID, err)
		}
	}
	_, _ = fmt.Fprintf(stdout, "register: %d clients active and ready\n", len(rows))
	return nil
}

// waitCommand waits until every address answers: any response below 500 counts.
func waitCommand(ctx context.Context, args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("wait", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	caFile := fs.String("ca-file", "", "the authority the servers' certificates chain to")
	timeout := fs.Duration("timeout", 5*time.Minute, "how long to wait for all addresses")
	if err := fs.Parse(args); err != nil || fs.NArg() == 0 || *timeout <= 0 {
		return fmt.Errorf("%w: wait needs one URL at least", errUsage)
	}
	cfg := &tls.Config{MinVersion: tls.VersionTLS12}
	if *caFile != "" {
		pem, err := os.ReadFile(filepath.Clean(*caFile))
		if err != nil {
			return err
		}
		cfg.RootCAs = x509.NewCertPool()
		if !cfg.RootCAs.AppendCertsFromPEM(pem) {
			return fmt.Errorf("%s holds no certificate", *caFile)
		}
	}
	client := &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{TLSClientConfig: cfg}}
	ctx, cancel := context.WithTimeout(ctx, *timeout)
	defer cancel()
	for _, u := range fs.Args() {
		var last string
		for {
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
			if err != nil {
				return fmt.Errorf("%w: %v", errUsage, err)
			}
			resp, err := client.Do(req)
			if err == nil {
				_ = resp.Body.Close()
				if resp.StatusCode < 500 {
					break
				}
				last = resp.Status
			} else {
				last = err.Error()
			}
			select {
			case <-ctx.Done():
				return fmt.Errorf("%s did not answer in %s: %s", u, *timeout, last)
			case <-time.After(pollEvery):
			}
		}
		_, _ = fmt.Fprintf(stdout, "wait: %s answers\n", u)
	}
	return nil
}
