package main

// The request of a scheduled sync, run by the CronJob of a source that has a schedule:
//
//	cortex request-sync --url <address> --token-file <file> [--timeout 30s]
//
// It reads the projected token of the schedule service account from --token-file and posts it
// once, as a bearer token, to --url: the schedule route of the index process for one source,
// http://<release>-results.<namespace>.svc:9091/internal/v1/sources/<id>/sync. It never retries;
// the next time of the schedule is the next attempt.
//
// It writes one line: the answer's status and, when the sync started, its job's id, or the
// answer's error code. It never writes the token.
//
// Exit codes: 0 the sync started (202), or a sync of the source runs already (409 sync-running);
// 1 any other answer, or none; 2 a wrong flag or a token file that cannot be read.

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// maxTokenBytes bounds the token file a request reads.
const maxTokenBytes = 64 << 10

func runRequestSync(ctx context.Context, args []string, stderr io.Writer, d deps) int {
	fs := flag.NewFlagSet("cortex request-sync", flag.ContinueOnError)
	fs.SetOutput(stderr)
	target := fs.String("url", "", "address of the schedule route of one source")
	tokenFile := fs.String("token-file", "", "file of the projected token of the schedule service account")
	timeout := fs.Duration("timeout", 30*time.Second, "time the request waits for its answer")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	u, err := url.Parse(*target)
	switch {
	case fs.NArg() != 0:
		_, _ = fmt.Fprintf(stderr, "cortex request-sync: unexpected arguments %q\n", fs.Args())
		return 2
	case err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil:
		_, _ = fmt.Fprintln(stderr, "cortex request-sync: --url is not an http or https address")
		return 2
	case *tokenFile == "" || *timeout <= 0:
		_, _ = fmt.Fprintln(stderr, "cortex request-sync: --token-file is required and --timeout must be positive")
		return 2
	}
	token, err := readToken(*tokenFile)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "cortex request-sync: the token file cannot be read: %v\n", err)
		return 2
	}
	client := d.client
	if client == nil {
		client = &http.Client{Timeout: *timeout}
	}
	ctx, cancel := context.WithTimeout(ctx, *timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u.String(), http.NoBody)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "cortex request-sync: %v\n", err)
		return 2
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := client.Do(req)
	if err != nil {
		_, _ = fmt.Fprintln(stderr, "cortex request-sync: no answer from the index process")
		return 1
	}
	defer func() { _ = resp.Body.Close() }()
	var answer struct {
		JobID string `json:"jobId"`
		Error string `json:"error"`
	}
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<10))
	_ = json.Unmarshal(bytes.TrimSpace(b), &answer)
	switch {
	case resp.StatusCode == http.StatusAccepted:
		_, _ = fmt.Fprintf(stderr, "cortex request-sync: the sync started, job %s\n", answer.JobID)
		return 0
	case resp.StatusCode == http.StatusConflict && answer.Error == "sync-running":
		_, _ = fmt.Fprintln(stderr, "cortex request-sync: a sync of the source runs already")
		return 0
	default:
		_, _ = fmt.Fprintf(stderr, "cortex request-sync: the index process answered %d %s\n", resp.StatusCode, answer.Error)
		return 1
	}
}

// readToken reads the token file, at most maxTokenBytes, without its surrounding space.
func readToken(name string) (string, error) {
	f, err := os.Open(filepath.Clean(name))
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close() }()
	b, err := io.ReadAll(io.LimitReader(f, maxTokenBytes+1))
	switch {
	case err != nil:
		return "", err
	case len(b) > maxTokenBytes:
		return "", fmt.Errorf("more than %d bytes", maxTokenBytes)
	}
	t := strings.TrimSpace(string(b))
	if t == "" || strings.ContainsAny(t, " \t\r\n") {
		return "", fmt.Errorf("not one token")
	}
	return t, nil
}
