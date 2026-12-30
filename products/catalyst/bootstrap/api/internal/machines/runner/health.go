package runner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// The types of a health check of the task patch.
const (
	HealthTCP  = "tcp"
	HealthHTTP = "http"
)

// The defaults and bounds of the health checks of one run.
const (
	DefaultHealthPath    = "/"
	DefaultHealthStatus  = http.StatusOK
	DefaultHealthTimeout = "5m"
	MaxHealthTimeout     = 30 * time.Minute
	MaxHealthChecks      = 20
)

// healthInterval is the pause between two attempts of a check that did not pass yet.
const healthInterval = 5 * time.Second

// healthPathRE is the path, with an optional query, of an http check.
var healthPathRE = regexp.MustCompile(`^/[A-Za-z0-9._~!$&'()*+,;=:@%/?-]*$`)

// maxHealthPath is the longest path of an http check.
const maxHealthPath = 1024

// healthTimeoutRE is the shape of the timeout of a check: whole seconds or minutes.
var healthTimeoutRE = regexp.MustCompile(`^[1-9][0-9]*[sm]$`)

// HealthCheck is one check of a patch policy. The runner makes it against the address of
// the machine once the patch is applied, and again once the machine rebooted: a tcp check
// passes when the port accepts a connection, an http check when GET http://<address>:<port><path>
// answers expectStatus. A check is tried again until it passes or its timeout ran out.
type HealthCheck struct {
	Type         string `json:"type"`
	Port         int    `json:"port"`
	Path         string `json:"path,omitempty"`
	ExpectStatus int    `json:"expectStatus,omitempty"`
	Timeout      string `json:"timeout,omitempty"`
}

// ParseHealthChecks reads the JSON list of --health-checks and fills the defaults: the
// path / and the status 200 of an http check, and the timeout 5m of every check. type and
// port are required; path and expectStatus belong to an http check; the timeout is a whole
// number of seconds or minutes from 1s to 30m. An empty text gives no check.
func ParseHealthChecks(s string) ([]HealthCheck, error) {
	if s == "" {
		return nil, nil
	}
	var checks []HealthCheck
	dec := json.NewDecoder(strings.NewReader(s))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&checks); err != nil {
		return nil, errors.New("must be a JSON list of {type, port, path, expectStatus, timeout}")
	}
	if dec.More() {
		return nil, errors.New("must be one JSON list")
	}
	if len(checks) == 0 || len(checks) > MaxHealthChecks {
		return nil, fmt.Errorf("must hold 1 to %d checks", MaxHealthChecks)
	}
	for i := range checks {
		if err := checks[i].fill(); err != nil {
			return nil, fmt.Errorf("check %d: %w", i+1, err)
		}
	}
	return checks, nil
}

// fill checks one health check and sets its defaults.
func (h *HealthCheck) fill() error {
	if h.Type != HealthTCP && h.Type != HealthHTTP {
		return errors.New("type must be tcp or http")
	}
	if h.Port < 1 || h.Port > 65535 {
		return errors.New("port must be from 1 to 65535")
	}
	if h.Type == HealthTCP && (h.Path != "" || h.ExpectStatus != 0) {
		return errors.New("path and expectStatus belong to an http check")
	}
	if h.Type == HealthHTTP {
		if h.Path == "" {
			h.Path = DefaultHealthPath
		}
		if len(h.Path) > maxHealthPath || !healthPathRE.MatchString(h.Path) {
			return errors.New("path must start with / and hold only the characters of a URL path and query")
		}
		if h.ExpectStatus == 0 {
			h.ExpectStatus = DefaultHealthStatus
		}
		if h.ExpectStatus < 100 || h.ExpectStatus > 599 {
			return errors.New("expectStatus must be an HTTP status from 100 to 599")
		}
	}
	if h.Timeout == "" {
		h.Timeout = DefaultHealthTimeout
	}
	if _, ok := healthTimeout(h.Timeout); !ok {
		return errors.New("timeout must be a duration from 1s to 30m, in whole seconds or minutes, such as 5m")
	}
	return nil
}

// healthTimeout reads the timeout of a check: a whole number of seconds (s) or minutes
// (m) from 1s to 30m. The playbooks hold the same rule.
func healthTimeout(s string) (time.Duration, bool) {
	if !healthTimeoutRE.MatchString(s) {
		return 0, false
	}
	n, err := strconv.Atoi(s[:len(s)-1])
	if err != nil || n > int(MaxHealthTimeout/time.Second) {
		return 0, false
	}
	d := time.Duration(n) * time.Second
	if s[len(s)-1] == 'm' {
		d *= 60
	}
	return d, d <= MaxHealthTimeout
}

// String names the check in a message.
func (h HealthCheck) String() string {
	if h.Type == HealthTCP {
		return "tcp " + strconv.Itoa(h.Port)
	}
	return "http " + strconv.Itoa(h.Port) + h.Path
}

// runHealthChecks makes every check against address, one after another, and returns
// whether all passed, with what the last attempt of the first failing check saw. The
// timeouts and the pauses run on c. A cancelled run returns ctx.Err().
func runHealthChecks(ctx context.Context, c clock, address string, checks []HealthCheck) (bool, string, error) {
	for _, h := range checks {
		passed, saw := h.run(ctx, c, address)
		if ctx.Err() != nil {
			return false, "", ctx.Err()
		}
		if !passed {
			return false, "the health check " + h.String() + " did not pass: " + saw, nil
		}
	}
	return true, "", nil
}

// run tries one check until it passes or its timeout ran out by c.
func (h HealthCheck) run(ctx context.Context, c clock, address string) (bool, string) {
	timeout, _ := healthTimeout(h.Timeout)
	ctx, cancel := within(ctx, c, timeout)
	defer cancel()
	addr := net.JoinHostPort(address, strconv.Itoa(h.Port))
	for {
		passed, saw := h.attempt(ctx, addr)
		if passed {
			return true, ""
		}
		if c.Sleep(ctx, healthInterval); ctx.Err() != nil {
			return false, saw
		}
	}
}

// attempt makes one attempt of the check against addr.
func (h HealthCheck) attempt(ctx context.Context, addr string) (bool, string) {
	if h.Type == HealthTCP {
		var d net.Dialer
		conn, err := d.DialContext(ctx, "tcp", addr)
		if err != nil {
			return false, err.Error()
		}
		_ = conn.Close()
		return true, ""
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+addr+h.Path, nil)
	if err != nil {
		return false, err.Error()
	}
	// The check goes to the machine itself, never through a proxy of the environment.
	tr := &http.Transport{Proxy: nil, DisableKeepAlives: true}
	defer tr.CloseIdleConnections()
	client := http.Client{Transport: tr, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.Do(req)
	if err != nil {
		return false, err.Error()
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxOutput))
	_ = resp.Body.Close()
	if resp.StatusCode != h.ExpectStatus {
		return false, fmt.Sprintf("the status %d, not %d", resp.StatusCode, h.ExpectStatus)
	}
	return true, ""
}
