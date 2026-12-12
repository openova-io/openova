// Command cortex-fetch is the program of a fetch Job: the only part of Cortex that talks to the
// outside. It fetches one git or web source under the connector's rules and posts each text
// file or page, then the end of the fetch, to the index process's result route:
//
//	cortex-fetch [--connector git] --url <https address> --ref <branch or tag> [--path <pattern>]...
//	    --run <run id> --results-url <address> --token-file <file> [--credential-file <file>]
//	    [--max-items N] [--max-item-bytes N] [--max-bytes N] [--cluster-cidrs <ranges>]
//	cortex-fetch --connector web --url <https address>... --run <run id> --results-url <address>
//	    --token-file <file> [--max-items N] [--max-item-bytes N] [--max-bytes N]
//	    [--cluster-cidrs <ranges>]
//
// A web fetch reads each page once and takes no credential, git reference or path. A git fetch
// names one repository. The credential is read from a file the secret store mounts and is sent
// to the remote only; the
// token of each post is re-read from its projected file. A refusal or a failure is posted as
// the run's reason, which names the rule and never holds the credential. It runs no shell and
// no other program. Exit codes: 0 a whole fetch was posted, 1 the fetch or a post failed, 2 bad
// flags.
package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/openova-io/openova/products/cortex/internal/ingest/connector"
	"github.com/openova-io/openova/products/cortex/internal/ingest/web"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	code := run(ctx, os.Args[1:], os.Stderr, nil)
	stop()
	os.Exit(code)
}

// repeated is a flag given once per value: --path, and --url of a web fetch.
type repeated []string

func (p *repeated) String() string     { return strings.Join(*p, ",") }
func (p *repeated) Set(v string) error { *p = append(*p, v); return nil }

// fetch holds one run's flags.
type fetch struct {
	src        connector.GitSource
	pages      []string // the pages of a web fetch
	limits     connector.Limits
	run        string
	resultsURL string
	tokenFile  string
	client     *http.Client
	log        *slog.Logger
}

func run(ctx context.Context, args []string, stderr io.Writer, fence *connector.Fence) int {
	log := slog.New(slog.NewJSONHandler(stderr, nil))
	fs := flag.NewFlagSet("cortex-fetch", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var f fetch
	var ps, urls repeated
	kind := fs.String("connector", "git", "the connector: git or web")
	fs.Var(&urls, "url", "https address of the repository, or of a page of a web fetch; repeated for web")
	fs.StringVar(&f.src.Ref, "ref", "main", "branch or tag")
	fs.Var(&ps, "path", "pattern of the paths to read; repeated")
	fs.StringVar(&f.run, "run", "", "the sync run")
	fs.StringVar(&f.resultsURL, "results-url", "", "address of the result route")
	fs.StringVar(&f.tokenFile, "token-file", "", "file of the token presented to the result route")
	credFile := fs.String("credential-file", "", "file of the credential presented to the remote")
	fs.IntVar(&f.limits.MaxItems, "max-items", 2000, "items of the fetch")
	fs.Int64Var(&f.limits.MaxItemBytes, "max-item-bytes", 1<<20, "bytes of one item")
	fs.Int64Var(&f.limits.MaxBytes, "max-bytes", 64<<20, "bytes read from the remote")
	cidrs := fs.String("cluster-cidrs", "", "comma-separated cluster ranges the fetch refuses")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() != 0 || len(urls) == 0 || f.run == "" || f.resultsURL == "" || f.tokenFile == "" {
		_, _ = fmt.Fprintln(stderr, "--url, --run, --results-url and --token-file are required")
		return 2
	}
	set := map[string]bool{}
	fs.Visit(func(fl *flag.Flag) { set[fl.Name] = true })
	switch {
	case *kind == "git" && len(urls) != 1:
		_, _ = fmt.Fprintln(stderr, "a git fetch names one --url")
		return 2
	case *kind == "web" && (set["ref"] || set["path"] || set["credential-file"]):
		_, _ = fmt.Fprintln(stderr, "a web fetch takes no --ref, --path or --credential-file")
		return 2
	case *kind == "git":
		f.src.URL, f.src.Paths = urls[0], ps
	case *kind == "web":
		f.pages = urls
	default:
		_, _ = fmt.Fprintln(stderr, "--connector is git or web")
		return 2
	}
	f.log = log
	f.client = &http.Client{Timeout: 30 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	if fence == nil {
		var err error
		if fence, err = connector.NewFence(strings.Split(*cidrs, ",")[:count(*cidrs)]...); err != nil {
			return f.fail(ctx, "the cluster ranges are not CIDRs")
		}
	}
	if *credFile != "" {
		cred, err := readBounded(*credFile, connector.MaxCredentialBytes)
		if err != nil {
			return f.fail(ctx, err.Error())
		}
		f.src.Credential = bytes.TrimSpace(cred)
	}
	posted := 0
	emit := func(it connector.Item) error {
		code, err := f.post(ctx, connector.Result{Run: f.run, Item: &connector.ResultItem{Path: it.Path, Content: it.Content}})
		switch {
		case err != nil:
			return err
		case code == http.StatusNoContent:
			posted++
		case code == http.StatusUnprocessableEntity: // the route does not take this item: skipped
		default:
			return fmt.Errorf("the result route answered %d", code)
		}
		return nil
	}
	tlsConf := &tls.Config{MinVersion: tls.VersionTLS12}
	var err error
	if f.pages != nil {
		_, err = web.Fetch(ctx, fence, tlsConf, web.Source{URLs: f.pages}, f.limits, emit)
	} else {
		_, err = connector.FetchGit(ctx, fence, tlsConf, f.src, f.limits, emit)
	}
	if err != nil {
		return f.fail(ctx, connector.Reason(err))
	}
	code, err := f.post(ctx, connector.Result{Run: f.run, Complete: &connector.ResultComplete{Count: posted}})
	if err != nil || code != http.StatusNoContent {
		log.Error("the end of the fetch was not taken", "status", code)
		return 1
	}
	log.Info("fetched", "run", f.run, "items", posted)
	return 0
}

// count is the number of comma-separated items of s; an empty s has none.
func count(s string) int {
	if s == "" {
		return 0
	}
	return strings.Count(s, ",") + 1
}

// fail posts the reason of a failed fetch and returns exit code 1.
func (f *fetch) fail(ctx context.Context, reason string) int {
	f.log.Error("the fetch failed", "run", f.run, "reason", reason)
	if code, err := f.post(ctx, connector.Result{Run: f.run, Failed: &connector.ResultFailed{Reason: reason}}); err != nil || code != http.StatusNoContent {
		f.log.Error("the failure was not taken", "status", code)
	}
	return 1
}

// post sends one result with the token of the token file, read again for each post because the
// kubelet renews it; a failure to connect or a 5xx answer is tried three times.
func (f *fetch) post(ctx context.Context, res connector.Result) (int, error) {
	body, err := json.Marshal(res)
	if err != nil {
		return 0, err
	}
	token, err := readBounded(f.tokenFile, 16<<10)
	if err != nil {
		return 0, errors.New("the token of the result route cannot be read")
	}
	var last error
	for attempt := 0; attempt < 3; attempt++ {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return 0, ctx.Err()
			case <-time.After(2 * time.Second):
			}
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, f.resultsURL, bytes.NewReader(body))
		if err != nil {
			return 0, errors.New("the result route's address is not valid")
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+string(bytes.TrimSpace(token)))
		resp, err := f.client.Do(req)
		if err != nil {
			last = errors.New("the result route cannot be reached")
			continue
		}
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
		_ = resp.Body.Close()
		if resp.StatusCode >= 500 {
			last = fmt.Errorf("the result route answered %d", resp.StatusCode)
			continue
		}
		return resp.StatusCode, nil
	}
	return 0, last
}

// readBounded reads a mounted file of at most limit bytes.
func readBounded(name string, limit int64) ([]byte, error) {
	file, err := os.Open(name) //nolint:gosec // the path is the Job's own mount, set by the index process
	if err != nil {
		return nil, errors.New("the credential or token file cannot be read")
	}
	defer func() { _ = file.Close() }()
	b, err := io.ReadAll(io.LimitReader(file, limit+1))
	switch {
	case err != nil:
		return nil, errors.New("the credential or token file cannot be read")
	case int64(len(b)) > limit:
		return nil, fmt.Errorf("the credential or token file is larger than %d bytes", limit)
	}
	return b, nil
}
