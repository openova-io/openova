package firstboot

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// logTarget is where the first boot's log goes: the deployment's
// cloud-init log of the provisioning service, with the deployment's token.
type logTarget struct {
	url   string
	token string
}

// newLogTarget returns the target, or false when the values do not name one
// (then the log stays on the node, as it does today). The parent keeps one log
// per node name, so the name says the region: a cloud that names its machines
// by a private address could give two regions the same one.
func newLogTarget(v Values, host string) (logTarget, bool) {
	api, id, token := v.Str("catalyst_api_url"), v.Str("deployment_id"), v.Str("kubeconfig_bearer_token")
	if api == "" || id == "" || token == "" {
		return logTarget{}, false
	}
	if region := v.Str("region"); region != "" && !strings.Contains(strings.ToLower(host), strings.ToLower(region)) {
		host = strings.TrimRight(region+"-"+host, "-")
	}
	u := strings.TrimRight(api, "/") + "/api/v1/deployments/" + url.PathEscape(id) + "/cloudinit-log?node=" + url.QueryEscape(host)
	return logTarget{url: u, token: token}, true
}

// pushClient sends over IPv4 with a bounded time and a verified certificate.
func pushClient() *http.Client {
	dialer := &net.Dialer{Timeout: 10 * time.Second}
	return &http.Client{
		Timeout: 20 * time.Second,
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, addr string) (net.Conn, error) {
				return dialer.DialContext(ctx, "tcp4", addr)
			},
		},
	}
}

// logClient is pushClient for the log. The log goes to the same service with
// the same token as the kubeconfig, so both follow the one value that says
// whether a fresh node can check that service's certificate (postClient).
func logClient(v Values) *http.Client {
	c := pushClient()
	if v.Bool("kubeconfig_insecure_tls") {
		c.Transport.(*http.Transport).TLSClientConfig = postClient(true).Transport.(*http.Transport).TLSClientConfig
	}
	return c
}

// bootLog is the file that holds the lines of this first boot: the log
// cloud-init writes them to, or, on a machine its owner gave, the program's
// own file. There the cloud-init log holds the owner's lines, which are not
// ours to send.
func bootLog(root string) string {
	if fileExists(filepath.Join(root, machineRecord)) {
		return filepath.Join(root, machineBootLog)
	}
	return filepath.Join(root, nodeLog)
}

func fileExists(p string) bool {
	_, err := os.Lstat(p)
	return err == nil
}

// machineLog is where the lines of the first boot go: to stderr, and on a
// machine its owner gave also to the program's own log. done closes it.
func machineLog(root string, stderr io.Writer) (log io.Writer, done func(), err error) {
	if !fileExists(filepath.Join(root, machineRecord)) {
		return stderr, func() {}, nil
	}
	f, err := os.OpenFile(filepath.Join(root, machineBootLog), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600) // #nosec G304 -- the program's own log in its state folder
	if err != nil {
		return nil, nil, fmt.Errorf("the log of the first boot: %w", err)
	}
	return io.MultiWriter(f, stderr), func() { _ = f.Close() }, nil
}

// nodeLogWriter opens the first boot's log for the lines of the detached
// uploader, which has no output of its own: a log that does not arrive says
// why on the node. The caller closes it.
func nodeLogWriter(path string) (*os.File, error) {
	return os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0) // #nosec G304 -- the cloud-init log of this node
}

// pushLog sends the log file once. A failure is returned for the log only:
// the first boot never fails because its log could not be sent.
func pushLog(ctx context.Context, c *http.Client, t logTarget, logFile string) error {
	data, err := os.ReadFile(logFile) // #nosec G304 -- the cloud-init log of this node
	if err != nil {
		return fmt.Errorf("read log: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, t.url, bytes.NewReader(data))
	if err != nil {
		return fmt.Errorf("log push: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+t.token)
	req.Header.Set("Content-Type", "text/plain")
	resp, err := c.Do(req)
	if err != nil {
		return fmt.Errorf("log push: %w", err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	if err := resp.Body.Close(); err != nil {
		return fmt.Errorf("log push: %w", err)
	}
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("log push: HTTP %d", resp.StatusCode)
	}
	return nil
}

// pushLoop sends the log `times` times, `every` apart. It logs a failure when
// it differs from the one before, so a parent that is away fills no log.
func pushLoop(ctx context.Context, c *http.Client, t logTarget, logFile string, every time.Duration, times int, log io.Writer) {
	last := ""
	for i := 0; i < times; i++ {
		now := ""
		if err := pushLog(ctx, c, t, logFile); err != nil {
			now = err.Error()
		}
		if now != "" && now != last {
			_, _ = fmt.Fprintf(log, "[firstboot] %s\n", now)
		}
		last = now
		if i+1 < times && sleepCtx(ctx, every) != nil {
			return
		}
	}
}
