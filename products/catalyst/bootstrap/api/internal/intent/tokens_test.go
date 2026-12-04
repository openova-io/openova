package intent

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// tokenBao serves the part of OpenBao RobotTokens uses, with the policy
// workload of catalyst-api's service account: login with role workload and
// the one service-account token it knows, then a read below the account's
// own subtree of mounted/. It records every request.
type tokenBao struct {
	mu       sync.Mutex
	values   map[string]string // path below mounted/data/ → token
	requests []string
}

func newTokenBao(t *testing.T) (*tokenBao, *httptest.Server) {
	b := &tokenBao{values: map[string]string{}}
	srv := httptest.NewServer(http.HandlerFunc(b.serve))
	t.Cleanup(srv.Close)
	return b, srv
}

func (b *tokenBao) serve(w http.ResponseWriter, r *http.Request) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.requests = append(b.requests, r.Method+" "+r.URL.Path)
	if r.URL.Path == "/v1/auth/kubernetes/login" {
		var in struct{ Role, JWT string }
		_ = json.NewDecoder(r.Body).Decode(&in)
		if in.Role != "workload" || in.JWT != "sa-jwt" {
			http.Error(w, `{"errors":["permission denied"]}`, http.StatusForbidden)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"auth": map[string]any{"client_token": "s.read", "lease_duration": 900}})
		return
	}
	path, ok := strings.CutPrefix(r.URL.Path, "/v1/mounted/data/catalyst-system/sa/catalyst-api-cutover-driver/")
	if r.Method != http.MethodGet || !ok || r.Header.Get("X-Vault-Token") != "s.read" {
		http.Error(w, `{"errors":["permission denied"]}`, http.StatusForbidden)
		return
	}
	v, ok := b.values[path]
	if !ok {
		http.Error(w, `{"errors":[]}`, http.StatusNotFound)
		return
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"data": map[string]string{"token": v}}})
}

func (b *tokenBao) reads() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	var out []string
	for _, r := range b.requests {
		if strings.HasPrefix(r, "GET ") {
			out = append(out, strings.TrimPrefix(r, "GET /v1/mounted/data/"))
		}
	}
	return out
}

// newTestRobotTokens is a RobotTokens on srv with a service-account token
// file and a clock that the test moves.
func newTestRobotTokens(t *testing.T, addr string, now *time.Time) *RobotTokens {
	t.Helper()
	f := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(f, []byte("sa-jwt\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return &RobotTokens{Addr: addr, TokenFile: f, HTTP: http.DefaultClient, Now: func() time.Time { return *now }}
}

func TestRobotTokensReadsEachRobotsOwnPath(t *testing.T) {
	bao, srv := newTokenBao(t)
	bao.values["gitea-robot-acme-iac-bot/e1"] = "tok-acme"
	bao.values["gitea-robot-catalyst-fleet-bot/e1"] = "tok-fleet"
	now := time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC)
	src := newTestRobotTokens(t, srv.URL, &now)

	for robot, want := range map[string]string{"acme-iac-bot": "tok-acme", "catalyst-fleet-bot": "tok-fleet"} {
		if got, err := src.Token(context.Background(), robot); err != nil || got != want {
			t.Errorf("Token(%s) = %q, %v; want %q", robot, got, err, want)
		}
	}
	reads := bao.reads()
	if len(reads) != 2 {
		t.Fatalf("reads %v, want one per robot", reads)
	}
	for _, p := range []string{RobotTokenPath("acme-iac-bot"), RobotTokenPath("catalyst-fleet-bot")} {
		if !strings.Contains(strings.Join(reads, " "), p) {
			t.Errorf("no read of mounted/data/%s in %v", p, reads)
		}
	}
	if p := RobotTokenPath("acme-iac-bot"); p != "catalyst-system/sa/catalyst-api-cutover-driver/gitea-robot-acme-iac-bot/e1" {
		t.Errorf("RobotTokenPath = %q", p)
	}
}

func TestRobotTokensCacheForFiveMinutes(t *testing.T) {
	bao, srv := newTokenBao(t)
	bao.values["gitea-robot-acme-iac-bot/e1"] = "tok-1"
	now := time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC)
	src := newTestRobotTokens(t, srv.URL, &now)
	ctx := context.Background()

	if got, err := src.Token(ctx, "acme-iac-bot"); err != nil || got != "tok-1" {
		t.Fatalf("first read: %q %v", got, err)
	}
	bao.mu.Lock()
	bao.values["gitea-robot-acme-iac-bot/e1"] = "tok-2"
	bao.mu.Unlock()
	now = now.Add(RobotTokenTTL - time.Second)
	if got, err := src.Token(ctx, "acme-iac-bot"); err != nil || got != "tok-1" || len(bao.reads()) != 1 {
		t.Fatalf("within the TTL: %q %v after %d reads; want tok-1 from the cache after 1 read", got, err, len(bao.reads()))
	}
	now = now.Add(time.Second)
	if got, err := src.Token(ctx, "acme-iac-bot"); err != nil || got != "tok-2" || len(bao.reads()) != 2 {
		t.Fatalf("at the TTL: %q %v after %d reads; want tok-2 read again", got, err, len(bao.reads()))
	}
	if RobotTokenTTL != 5*time.Minute {
		t.Errorf("RobotTokenTTL = %s, want 5m", RobotTokenTTL)
	}
}

func TestRobotTokensRefuseAMissingToken(t *testing.T) {
	bao, srv := newTokenBao(t)
	bao.values["gitea-robot-catalyst-fleet-bot/e1"] = "tok-fleet"
	bao.values["gitea-robot-empty-iac-bot/e1"] = ""
	now := time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC)
	src := newTestRobotTokens(t, srv.URL, &now)
	ctx := context.Background()

	got, err := src.Token(ctx, "acme-iac-bot")
	if err == nil || got != "" || !strings.Contains(err.Error(), "robot acme-iac-bot has no token in OpenBao at mounted/"+RobotTokenPath("acme-iac-bot")) {
		t.Fatalf("absent token: %q, %v; want an error naming the robot and its path", got, err)
	}
	if got, err := src.Token(ctx, "empty-iac-bot"); err == nil || got != "" {
		t.Fatalf("empty token: %q, %v; want an error", got, err)
	}
	bao.mu.Lock()
	bao.values["gitea-robot-acme-iac-bot/e1"] = "tok-acme"
	bao.mu.Unlock()
	if got, err := src.Token(ctx, "acme-iac-bot"); err != nil || got != "tok-acme" {
		t.Fatalf("after the token is written: %q, %v; a refusal must not be cached", got, err)
	}
}

func TestRobotTokensRefuseBadInput(t *testing.T) {
	bao, srv := newTokenBao(t)
	bao.values["gitea-robot-acme-iac-bot/e1"] = "tok-acme"
	now := time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC)
	ctx := context.Background()

	for _, robot := range []string{"", "Acme-iac-bot", "acme/iac-bot", "../acme"} {
		if _, err := newTestRobotTokens(t, srv.URL, &now).Token(ctx, robot); err == nil {
			t.Errorf("Token accepted robot %q", robot)
		}
	}
	if _, err := newTestRobotTokens(t, "", &now).Token(ctx, "acme-iac-bot"); err == nil {
		t.Error("Token without an OpenBao address: no error")
	}
	if len(bao.requests) != 0 {
		t.Errorf("requests sent for bad input: %v", bao.requests)
	}
	wrongJWT := newTestRobotTokens(t, srv.URL, &now)
	if err := os.WriteFile(wrongJWT.TokenFile, []byte("other-jwt"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got, err := wrongJWT.Token(ctx, "acme-iac-bot"); err == nil || got != "" || len(bao.reads()) != 0 {
		t.Errorf("refused login: %q, %v after reads %v; want an error and no read", got, err, bao.reads())
	}
	if src := NewRobotTokens(" http://openbao.openbao.svc.cluster.local:8200 "); src.Addr != "http://openbao.openbao.svc.cluster.local:8200" || src.TokenFile != RobotTokenFile || RobotTokenRole != "workload" {
		t.Errorf("NewRobotTokens: %+v, role %s", src, RobotTokenRole)
	}
}
