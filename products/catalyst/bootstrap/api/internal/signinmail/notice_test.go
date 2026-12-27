package signinmail

import (
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/notifycallers"
)

// smtpListener is the mail server, of the environment too: it counts the
// connections and closes each one.
func smtpListener(t *testing.T) (host, port string, dials *atomic.Int32) {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	host, port, err = net.SplitHostPort(l.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	withEnv(t, host, "", "")
	t.Setenv("CATALYST_SMTP_PORT", port)
	t.Setenv("CATALYST_SMTP_FROM", "noreply@env.example.test")
	dials = &atomic.Int32{}
	go func() {
		for {
			conn, err := l.Accept()
			if err != nil {
				return
			}
			dials.Add(1)
			_ = conn.Close()
		}
	}()
	return host, port, dials
}

// TestSend_WayOfTheCode: which way a sign-in code takes. An API with an address
// and a token file of its own is a caller of the service in every mail mode, but
// for a receiver on its own mail server; with the address alone the mail mode
// decides.
func TestSend_WayOfTheCode(t *testing.T) {
	const pin = "481516"
	const other, own = "owner@example.org", "owner@t1.example.test"
	const (
		noTokenFile = iota // the variable is not set
		goodToken
		missingToken // the variable names a file that does not exist
		emptyToken
	)
	for name, c := range map[string]struct {
		mode   string
		to     string
		token  int
		drop   string // key the mail server's Secret lacks, "all" = no Secret
		status int    // what the service answers, 0 = 202
		posts  int32  // requests at the service
		dials  int32  // connections at the mail server
		err    string // part of the error, "" = none
	}{
		"a: caller, mode local":              {mode: "local", to: other, token: goodToken, posts: 1},
		"a: caller, no mode":                 {mode: "", to: other, token: goodToken, posts: 1},
		"a: caller, mode relay":              {mode: "relay", to: other, token: goodToken, posts: 1},
		"a: caller, mode none":               {mode: "none", to: other, token: goodToken, posts: 1},
		"a: caller, mode parent":             {mode: "parent", to: other, token: goodToken, posts: 1},
		"a: caller, the service refuses":     {mode: "local", to: other, token: goodToken, status: 503, posts: 1, err: "answered 503"},
		"b: address only, mode local":        {mode: "local", to: other, token: noTokenFile, dials: 1, err: "EOF"},
		"b: address only, no mode":           {mode: "", to: other, token: noTokenFile, dials: 1, err: "EOF"},
		"c: address only, mode parent":       {mode: "parent", to: other, token: noTokenFile, err: notifycallers.DefaultTokenFile},
		"d: caller, token file missing":      {mode: "local", to: other, token: missingToken, err: "notification token"},
		"d: caller, token file is empty":     {mode: "local", to: other, token: emptyToken, err: "notification token"},
		"d: parent, token file not there":    {mode: "parent", to: other, token: missingToken, err: "notification token"},
		"e: own domain, mode local":          {mode: "local", to: own, token: goodToken, dials: 1, err: "EOF"},
		"e: own domain, no mode":             {mode: "", to: own, token: goodToken, dials: 1, err: "EOF"},
		"e: own domain, capital letters":     {mode: "local", to: "Owner@T1.Example.TEST", token: goodToken, dials: 1, err: "EOF"},
		"e: a domain below the own":          {mode: "local", to: "owner@a.t1.example.test", token: goodToken, posts: 1},
		"e: the domain above the own":        {mode: "local", to: "owner@example.test", token: goodToken, posts: 1},
		"e: own domain, mode relay":          {mode: "relay", to: own, token: goodToken, posts: 1},
		"e: own domain, mode none":           {mode: "none", to: own, token: goodToken, posts: 1},
		"e: own domain, mode parent":         {mode: "parent", to: own, token: goodToken, posts: 1},
		"e: own domain, unknown mode":        {mode: "other", to: own, token: goodToken, posts: 1},
		"e: own domain unknown, no Secret":   {mode: "local", to: own, token: goodToken, drop: "all", posts: 1},
		"e: own domain unknown, no sender":   {mode: "local", to: own, token: goodToken, drop: "smtp-from", posts: 1},
		"e: own domain unknown, no password": {mode: "local", to: own, token: goodToken, drop: "smtp-pass", posts: 1},
		"e: the sender of the environment":   {mode: "local", to: "owner@env.example.test", token: goodToken, drop: "all", posts: 1},
	} {
		t.Run(name, func(t *testing.T) {
			var posts atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				// Send asks first and then SendNotice, each c.posts times.
				allowance := ""
				if posts.Add(1) > c.posts {
					allowance = "storefront"
				}
				if got := r.Header.Get("Notice-Allowance"); got != allowance {
					t.Errorf("Notice-Allowance = %q, want %q", got, allowance)
				}
				body, _ := io.ReadAll(r.Body)
				if r.Method != http.MethodPost || r.URL.Path != "/v1/notices" {
					t.Errorf("request %s %s, want POST /v1/notices", r.Method, r.URL.Path)
				}
				if got := r.Header.Get("Authorization"); got != "Bearer projected" {
					t.Errorf("Authorization = %q, want the bearer of the token file", got)
				}
				if !strings.Contains(string(body), pin) || !strings.Contains(string(body), c.to) {
					t.Error("the notice holds no code or no address")
				}
				if c.status != 0 {
					w.WriteHeader(c.status)
					return
				}
				w.WriteHeader(http.StatusAccepted)
				_, _ = io.WriteString(w, `{"state":"sent"}`)
			}))
			t.Cleanup(srv.Close)
			host, port, dials := smtpListener(t)

			token := filepath.Join(t.TempDir(), "token")
			content := map[int]string{goodToken: "projected\n", emptyToken: "\n"}
			if text, there := content[c.token]; there {
				if err := os.WriteFile(token, []byte(text), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if c.token == noTokenFile {
				token = ""
			}
			t.Setenv(notifycallers.EnvURL, srv.URL)
			t.Setenv(notifycallers.EnvTokenFile, token)

			document := variablesDocument()
			if c.mode != "" {
				document = variablesDocument("MAIL_MODE", c.mode)
			}
			objects := []runtime.Object{document}
			if c.drop != "all" {
				data := map[string]string{
					"smtp-host": host, "smtp-port": port, "smtp-from": "noreply@t1.example.test",
					"smtp-user": "noreply", "smtp-pass": "generated-in-cluster",
				}
				delete(data, c.drop)
				objects = append(objects, mailSecret(data))
			}
			withClient(t, fake.NewSimpleClientset(objects...), nil)

			err := Send(c.to, pin)
			switch {
			case c.err == "" && err != nil:
				t.Errorf("Send = %v, want no error", err)
			case c.err != "" && (err == nil || !strings.Contains(err.Error(), c.err)):
				t.Errorf("Send = %v, want an error with %q", err, c.err)
			}
			if err != nil && (strings.Contains(err.Error(), pin) || strings.Contains(err.Error(), c.to)) {
				t.Errorf("the error names the code or the address: %v", err)
			}
			notice := func() { // SendNotice takes the same way and never the mail server
				err := SendNotice(c.to, pin)
				switch {
				case c.dials > 0:
					if !errors.Is(err, ErrNotCarried) {
						t.Errorf("SendNotice = %v, want ErrNotCarried", err)
					}
				case c.err == "" && err != nil:
					t.Errorf("SendNotice = %v, want no error", err)
				case c.err != "" && (err == nil || !strings.Contains(err.Error(), c.err)):
					t.Errorf("SendNotice = %v, want an error with %q", err, c.err)
				}
				if got := posts.Load(); got != 2*c.posts {
					t.Errorf("%d requests at the service after SendNotice, want %d", got, 2*c.posts)
				}
				if got := dials.Load(); got != c.dials {
					t.Errorf("SendNotice connected to the mail server")
				}
			}
			defer notice()
			if got := posts.Load(); got != c.posts {
				t.Errorf("%d requests at the service, want %d", got, c.posts)
			}
			if got := dials.Load(); got != c.dials {
				t.Errorf("%d connections at the mail server, want %d", got, c.dials)
			}
		})
	}
}
