package parentcall

import (
	"bytes"
	"context"
	"crypto/rsa"
	"encoding/json"
	"errors"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/released"
)

// signedLines are the lines that both readers are held to: ReadLine and ReadUnknown here, and
// the acceptance suite's own (check_parent_silent.go).
type signedLines struct {
	Calls []struct {
		Name, Line, Route string
		At                time.Time
		Status            int
		Outcome           Outcome
	}
	Unknown []struct {
		Name, Line string
		At         time.Time
	}
	NoCalls []struct{ Name, Line string } `json:"no_calls"`
}

func fixture(t *testing.T) signedLines {
	t.Helper()
	raw, err := os.ReadFile("testdata/signed-call-lines.json")
	if err != nil {
		t.Fatal(err)
	}
	var f signedLines
	if err := json.Unmarshal(raw, &f); err != nil || len(f.Calls) < 3 || len(f.NoCalls) < 11 || len(f.Unknown) == 0 {
		t.Fatalf("%v; %d calls and %d other lines", err, len(f.Calls), len(f.NoCalls))
	}
	return f
}

func TestReadLine(t *testing.T) {
	f := fixture(t)
	for _, l := range f.Calls {
		if c, ok := ReadLine([]byte(l.Line)); !ok || !c.At.Equal(l.At) || c.Route != l.Route || c.Status != l.Status || c.Outcome != l.Outcome || outcomeOf(l.Status) != l.Outcome {
			t.Errorf("%s: %+v %t", l.Name, c, ok)
		}
		if _, ok := ReadUnknown([]byte(l.Line)); ok {
			t.Errorf("%s: the caller of a signed call is not known", l.Name)
		}
	}
	for _, l := range f.Unknown {
		if at, ok := ReadUnknown([]byte(l.Line)); !ok || !at.Equal(l.At) {
			t.Errorf("%s: %s %t", l.Name, at, ok)
		}
		if c, ok := ReadLine([]byte(l.Line)); ok {
			t.Errorf("%s is taken for a call of the parent: %+v", l.Name, c)
		}
	}
	for _, l := range f.NoCalls {
		if _, ok := ReadUnknown([]byte(l.Line)); ok {
			t.Errorf("%s is taken for a call that nobody can tell the caller of", l.Name)
		}
		if c, ok := ReadLine([]byte(l.Line)); ok {
			t.Errorf("%s is taken for a call of the parent: %+v", l.Name, c)
		}
	}
}

// keys lists the names of a JSON object.
func keys(t *testing.T, object string) []string {
	t.Helper()
	var o map[string]any
	if err := json.Unmarshal([]byte(object), &o); err != nil {
		t.Fatal(err)
	}
	return slices.Sorted(maps.Keys(o))
}

// TestASignedCallLeavesOneLine: whatever became of it, the line says so, in the
// words that the readers are held to.
func TestASignedCallLeavesOneLine(t *testing.T) {
	_, form, _ := strings.Cut(fixture(t).Calls[0].Line, " ")
	s := newSigner(t)
	answers := func(status int) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(status) }
	}
	for name, c := range map[string]struct {
		gate   error
		serve  http.HandlerFunc
		status int
		want   Outcome
	}{
		"created":                      {nil, answers(201), 201, LetIn},
		"a body and no status":         {nil, func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("x")) }, 200, LetIn},
		"nothing written":              {nil, func(http.ResponseWriter, *http.Request) {}, 200, LetIn},
		"only the first status counts": {nil, func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(503); w.WriteHeader(200) }, 503, NotServed},
		"the handler refuses":          {nil, answers(403), 403, Refused},
		"the handler fails":            {nil, answers(500), 500, NotServed},
		"the handler panics":           {nil, func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) }, 500, NotServed},
		"released":                     {released.ErrReleased, answers(201), 401, Refused},
		"release not known":            {errors.New("no answer"), answers(201), 503, NotServed},
	} {
		t.Run(name, func(t *testing.T) {
			var log bytes.Buffer
			v := Verifier{OwnFQDN: func() string { return own }, ParentKey: s.PublicRSAKey, Gate: func(context.Context) error { return c.gate },
				Log: slog.New(slog.NewJSONHandler(&log, nil))}
			token := ""
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				token, _ = bearer(r)
				w.Header().Set("Connection", "close")
				func() {
					defer func() {
						if p := recover(); p != nil && p != http.ErrAbortHandler {
							t.Errorf("panic %v", p)
						}
					}()
					v.Only(JobsImport)(c.serve).ServeHTTP(w, r)
				}()
			}))
			resp, err := Client(&http.Client{}, s, own, JobsImport).Post(srv.URL+"/route", "application/json", strings.NewReader("{}"))
			if err != nil {
				t.Fatal(err)
			}
			_ = resp.Body.Close()
			srv.Close() // the handler has returned: the log is whole
			var lines []string
			for _, l := range strings.Split(log.String(), "\n") {
				if got, ok := ReadLine([]byte("2026-12-06T12:40:01Z " + l)); ok {
					lines = append(lines, l)
					if got.Route != "/route" || got.Status != c.status || got.Outcome != c.want {
						t.Errorf("%+v, want %d %s", got, c.status, c.want)
					}
				}
			}
			if len(lines) != 1 {
				t.Fatalf("%d lines, want 1: %s", len(lines), log.String())
			}
			if got, want := keys(t, lines[0]), keys(t, form); !slices.Equal(got, want) {
				t.Errorf("the line holds %v, the readers are held to %v", got, want)
			}
			for _, part := range strings.Split(token, ".") {
				if part == "" || strings.Contains(log.String(), part) {
					t.Error("no token arrived, or the log holds a part of it")
				}
			}
		})
	}
}

// TestACallWithoutTheParentsSignatureLeavesNoLine: it is refused, and it is
// nobody's call. Only where the parent's key could not be read, the line says
// that its caller is not known.
func TestACallWithoutTheParentsSignatureLeavesNoLine(t *testing.T) {
	parent, stranger := newSigner(t), newSigner(t)
	for name, c := range map[string]struct {
		client *http.Client
		key    func() (*rsa.PublicKey, error)
		want   int
	}{
		"no token":            {&http.Client{}, parent.PublicRSAKey, 401},
		"another key":         {Client(&http.Client{}, stranger, own, JobsImport), parent.PublicRSAKey, 401},
		"another Sovereign":   {Client(&http.Client{}, parent, "other.example.test", JobsImport), parent.PublicRSAKey, 401},
		"another route":       {Client(&http.Client{}, parent, own, TofuArchive), parent.PublicRSAKey, 401},
		"the key is not read": {Client(&http.Client{}, parent, own, JobsImport), func() (*rsa.PublicKey, error) { return nil, errors.New("no file") }, 503},
	} {
		t.Run(name, func(t *testing.T) {
			var log bytes.Buffer
			v := Verifier{OwnFQDN: func() string { return own }, ParentKey: c.key, Gate: func(context.Context) error { return nil }, Log: slog.New(slog.NewJSONHandler(&log, nil))}
			srv := httptest.NewServer(v.Only(JobsImport)(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Error("the handler was reached") })))
			status, _ := post(t, c.client, srv.URL)
			srv.Close()
			if status != c.want || !strings.Contains(log.String(), "hand-over call refused") || strings.Contains(log.String(), LineMessage) {
				t.Errorf("%d, want %d; log %s", status, c.want, log.String())
			}
			if _, unknown := ReadUnknown([]byte("2026-12-06T12:40:04Z " + strings.TrimSpace(log.String()))); unknown != (c.want == 503) {
				t.Errorf("the caller is not known: %t; log %s", unknown, log.String())
			}
		})
	}
}
