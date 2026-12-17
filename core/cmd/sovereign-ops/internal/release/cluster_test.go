package release

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"testing"
)

// listServer serves the Secret list: page answers one request with its limit
// and continue token. It keeps the limit and the continue token of every
// request.
type listServer struct {
	limits []int
	conts  []string
	page   func(limit int, cont string) string
}

func (l *listServer) start(t *testing.T, maxBody int64) *apiServer {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/secrets" || r.Header.Get("Authorization") != "Bearer t" {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		limit, err := strconv.Atoi(r.URL.Query().Get("limit"))
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		cont := r.URL.Query().Get("continue")
		l.limits = append(l.limits, limit)
		l.conts = append(l.conts, cont)
		_, _ = w.Write([]byte(l.page(limit, cont)))
	}))
	t.Cleanup(srv.Close)
	return &apiServer{base: srv.URL, token: "t", client: srv.Client(), maxBody: maxBody}
}

func page(cont string, items ...string) string {
	return fmt.Sprintf(`{"metadata":{"continue":%q},"items":[%s]}`, cont, strings.Join(items, ","))
}

func item(ns, name string, keys ...string) string {
	var data []string
	for _, k := range keys {
		data = append(data, fmt.Sprintf("%q:\"dmFsdWU=\"", k))
	}
	return fmt.Sprintf(`{"metadata":{"namespace":%q,"name":%q},"type":"Opaque","data":{%s}}`, ns, name, strings.Join(data, ","))
}

func names(list []secretItem) []string {
	var out []string
	for _, s := range list {
		keys := append([]string(nil), s.Keys...)
		sort.Strings(keys)
		out = append(out, s.Namespace+"/"+s.Name+":"+strings.Join(keys, ","))
	}
	return out
}

func TestSecretsListedPageByPage(t *testing.T) {
	const tok1, tok2 = "c+1/=a&b", "c+2/="
	l := &listServer{page: func(_ int, cont string) string {
		switch cont {
		case "":
			return page(tok1, item("a", "one", "k2", "k1"))
		case tok1:
			return page(tok2, item("b", "two", "POWERDNS_API_KEY"))
		case tok2:
			return page("", item("c", "three"))
		}
		return `{"kind":"Status","message":"unknown continue token"}`
	}}
	got, err := l.start(t, 0).secrets(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"a/one:k1,k2", "b/two:POWERDNS_API_KEY", "c/three:"}; !reflect.DeepEqual(names(got), want) {
		t.Fatalf("items %q", names(got))
	}
	if !reflect.DeepEqual(l.limits, []int{500, 500, 500}) || !reflect.DeepEqual(l.conts, []string{"", tok1, tok2}) {
		t.Fatalf("limits %v, continue tokens %q", l.limits, l.conts)
	}
}

func TestSecretsListThatNeverEndsIsRefused(t *testing.T) {
	n := 0
	l := &listServer{page: func(int, string) string {
		n++
		return page("next-"+strconv.Itoa(n), item("a", "s"+strconv.Itoa(n), "k"))
	}}
	got, err := l.start(t, 0).secrets(context.Background())
	if err == nil || !strings.Contains(err.Error(), "the list did not end after 1000 requests") || got != nil {
		t.Fatalf("list %d items: %v", len(got), err)
	}
	if len(l.limits) != 1000 {
		t.Fatalf("%d requests", len(l.limits))
	}
}

// A page whose answer is longer than the step reads is asked again with half
// the limit; no answer is cut.
func TestSecretsPageTooLongIsAskedSmaller(t *testing.T) {
	l := &listServer{page: func(limit int, _ string) string {
		pad := ""
		if limit > 100 {
			pad = strings.Repeat("x", 400)
		}
		return page("", item("a", "s"+pad, "k"))
	}}
	got, err := l.start(t, 300).secrets(context.Background())
	if err != nil || len(got) != 1 || got[0].Name != "s" {
		t.Fatalf("list %v: %v", got, err)
	}
	if !reflect.DeepEqual(l.limits, []int{500, 250, 125, 62}) {
		t.Fatalf("limits %v", l.limits)
	}

	l = &listServer{page: func(int, string) string { return page("", item("a", strings.Repeat("x", 400))) }}
	got, err = l.start(t, 300).secrets(context.Background())
	if !errors.Is(err, errTooLong) || got != nil {
		t.Fatalf("list %v: %v", got, err)
	}
	if !reflect.DeepEqual(l.limits, []int{500, 250, 125, 62, 31, 15, 7, 3, 1}) {
		t.Fatalf("limits %v", l.limits)
	}
}

// exists and remove ask for the object's metadata only, never its value.
func TestExistsAndRemoveAskForMetadataOnly(t *testing.T) {
	var accepts []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		accepts = append(accepts, r.Method+" "+r.Header.Get("Accept"))
		_, _ = w.Write([]byte(`{"kind":"PartialObjectMetadata"}`))
	}))
	t.Cleanup(srv.Close)
	a := &apiServer{base: srv.URL, token: "t", client: srv.Client()}
	if ok, err := a.exists(context.Background(), saPath); !ok || err != nil {
		t.Fatalf("exists: %v %v", ok, err)
	}
	if err := a.remove(context.Background(), saPath); err != nil {
		t.Fatal(err)
	}
	if want := []string{"GET " + metaOnly, "DELETE " + metaOnly}; !reflect.DeepEqual(accepts, want) {
		t.Fatalf("Accept %q", accepts)
	}
}
