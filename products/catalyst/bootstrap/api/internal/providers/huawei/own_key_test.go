package huawei

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers"
)

// keysOf lists the user's keys as the vendor's API reference shows them.
const keysOf = `{"credentials":[{"user_id":"u1","access":"AKPROBE","status":"active","create_time":"2026-11-01T00:00:00.000000Z","description":""},` +
	`{"user_id":"u1","access":"AK2","status":"inactive","create_time":"2026-11-02T00:00:00.000000Z","description":""}]}`

// identityFake answers the identity address: by method and path, a status and a
// body.
type identityFake struct {
	answers map[string][2]string
	sent    []string
}

func (f *identityFake) serve(t *testing.T) providers.ProviderCreds {
	t.Helper()
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		call := r.Method + " " + r.URL.Path
		f.sent = append(f.sent, strings.TrimSpace(call+" "+string(body)))
		if !strings.HasPrefix(r.Header.Get("Authorization"), hwAlgorithm+" Access=AKPROBE,") || r.Header.Get("X-Project-Id") != "" {
			t.Errorf("%s is signed as %q for the project %q", call, r.Header.Get("Authorization"), r.Header.Get("X-Project-Id"))
		}
		a, ok := f.answers[call]
		if !ok {
			a = [2]string{"404", `{"error_msg":"The API does not exist or has not been published in the environment","error_code":"APIGW.0101"}`}
		}
		if a[0] == "cut" {
			panic(http.ErrAbortHandler)
		}
		code := http.StatusOK
		_, _ = fmt.Sscan(a[0], &code)
		w.WriteHeader(code)
		_, _ = w.Write([]byte(a[1]))
	}))
	t.Cleanup(srv.Close)
	creds := probeCreds()
	creds.Raw[authURLKey] = srv.URL + "/v3"
	return creds
}

func candidate() providers.OwnKeyManager { return New().OwnKeyCandidate() }

// TestOwnKeysPublished: one read tells whether the identity address publishes
// the keys of a caller; an answer that says neither is an error.
func TestOwnKeysPublished(t *testing.T) {
	for name, c := range map[string]struct {
		answer    [2]string
		published bool
		said      string
	}{
		"published":            {[2]string{"200", keysOf}, true, "200"},
		"published, no right":  {[2]string{"403", `{"error_msg":"no","error_code":"IAM.0003"}`}, true, "403 IAM.0003"},
		"not published":        {[2]string{"404", `{"error_code":"APIGW.0101"}`}, false, "404 APIGW.0101"},
		"another 404":          {[2]string{"404", ""}, false, ""},
		"a proxy's 403":        {[2]string{"403", "<html/>"}, false, ""},
		"the key is not known": {[2]string{"401", `{"error_code":"APIGW.0301"}`}, false, ""},
		"5xx":                  {[2]string{"503", ""}, false, ""},
		"no answer":            {[2]string{"cut", ""}, false, ""},
	} {
		f := &identityFake{answers: map[string][2]string{"GET " + keysPath: c.answer}}
		got, said, err := New().OwnKeysPublished(context.Background(), f.serve(t))
		if got != c.published || said != c.said || (err != nil) != (c.said == "") {
			t.Errorf("%s: %v, %q, %v", name, got, said, err)
		}
		for _, s := range f.sent {
			if s != "GET "+keysPath {
				t.Errorf("%s: sent %s", name, s)
			}
		}
	}
	// The address is never guessed.
	for _, address := range []string{"", "http://iam.cloud.test/v3", "iam.cloud.test"} {
		creds := probeCreds()
		creds.Raw[authURLKey] = address
		if _, _, err := New().OwnKeysPublished(context.Background(), creds); err == nil || !strings.Contains(err.Error(), "refused before any request") {
			t.Errorf("%q: %v", address, err)
		}
	}
}

// TestCandidateIsNoManager: the pack says none until the measurement was made.
func TestCandidateIsNoManager(t *testing.T) {
	var p any = New()
	if _, ok := p.(providers.OwnKeyManager); ok {
		t.Fatal("the adapter has the own-key verbs; nobody measured them on this cloud")
	}
}

// TestIdentityAddress: one address in one form, however the installation wrote it,
// and none where there is none.
func TestIdentityAddress(t *testing.T) {
	for given, want := range map[string]string{
		"https://iam.cloud.test/v3":     "https://iam.cloud.test",
		"https://IAM.cloud.test/v3/":    "https://iam.cloud.test",
		" https://iam.cloud.test:8443 ": "https://iam.cloud.test:8443",
		"https://cloud.test/iam/v3":     "https://cloud.test/iam",
		"http://iam.cloud.test/v3":      "",
		"iam.cloud.test":                "",
		"":                              "",
	} {
		creds := probeCreds()
		creds.Raw[authURLKey] = given
		if got, err := candidate().IdentityAddress(creds); got != want || (err != nil) != (want == "") {
			t.Errorf("%q: %q, %v", given, got, err)
		}
	}
}

// TestAnswerToCall: each kind is one read at its own service, and a refusal is
// told as that service gave it.
func TestAnswerToCall(t *testing.T) {
	const api, obs = `!401 {"error_code":"APIGW.0301"}`, `!403 <Error><Code>InvalidAccessKeyId</Code><Message>AKPROBE</Message></Error>`
	for kind, c := range map[string]struct{ path, body, off, said string }{
		"identity": {"/vpcs", `{"vpcs":[]}`, api, "401 APIGW.0301"},
		"machines": {"/cloudservers/detail", `{"servers":[]}`, api, "401 APIGW.0301"},
		"storage":  {"/", buckets("b"), obs, "403 InvalidAccessKeyId"},
	} {
		// Every other path answers 404.
		fakeCloud(t, map[string]string{c.path: c.body})
		if ok, said, err := candidate().AnswerToCall(context.Background(), probeCreds(), kind); !ok || said != "200" || err != nil {
			t.Errorf("%s: %v, %q, %v", kind, ok, said, err)
		}
		fakeCloud(t, map[string]string{c.path: c.off})
		if ok, said, err := candidate().AnswerToCall(context.Background(), probeCreds(), kind); ok || said != c.said || err != nil {
			t.Errorf("%s, refused: %v, %q, %v", kind, ok, said, err)
		}
	}
	if _, _, err := candidate().AnswerToCall(context.Background(), probeCreds(), "database"); err == nil {
		t.Error("a kind that is not known is taken")
	}
}

func TestCandidateInspect(t *testing.T) {
	one := func(id, more string) [2]string {
		return [2]string{"200", `{"credential":{"user_id":"u1","access":"` + id + `","status":"active"` + more + `}}`}
	}
	f := &identityFake{answers: map[string][2]string{"GET " + keysPath: {"200", keysOf},
		"GET " + keysPath + "/AKPROBE": one("AKPROBE", `,"last_use_time":"2026-11-30T10:01:02.000000Z"`), "GET " + keysPath + "/AK2": one("AK2", "")}}
	got, err := candidate().InspectOwnKeys(context.Background(), f.serve(t))
	if err != nil || got.User != "u1" || len(got.Keys) != 2 || !got.Keys[0].Active || got.Keys[1].Active ||
		got.Keys[0].LastUsedAt.Second() != 2 || got.Keys[0].LastUsedUnread != "" || !got.Keys[1].LastUsedAt.IsZero() || got.Keys[1].LastUsedUnread != providers.NoUseReported {
		t.Fatalf("%+v, %v", got, err)
	}
	// A reading that failed never says that the key was not used.
	for name, a := range map[string][2]string{
		"an empty answer": {"200", `{}`}, "another key": one("AKPROBE", ""), "throttled": {"429", `{}`}, "no time": one("AK2", `,"last_use_time":"yesterday"`),
	} {
		f.answers["GET "+keysPath+"/AK2"] = a
		got, err := candidate().InspectOwnKeys(context.Background(), f.serve(t))
		if err != nil || !got.Keys[1].LastUsedAt.IsZero() || got.Keys[1].LastUsedUnread == "" || got.Keys[1].LastUsedUnread == providers.NoUseReported {
			t.Errorf("%s: %+v, %v", name, got, err)
		}
	}
	for name, list := range map[string]string{
		"a state that is not known":   strings.Replace(keysOf, "inactive", "expired", 1),
		"two users":                   strings.Replace(keysOf, "u1", "u2", 1),
		"the signer is not in it":     strings.Replace(keysOf, "AKPROBE", "AKOTHER", 1),
		"no key":                      `{"credentials":[]}`,
		"no answer of the service":    "<html/>",
		"a key that names no user id": strings.Replace(keysOf, `"user_id":"u1",`, "", 1),
	} {
		f := &identityFake{answers: map[string][2]string{"GET " + keysPath: {"200", list}}}
		if got, err := candidate().InspectOwnKeys(context.Background(), f.serve(t)); err == nil {
			t.Errorf("%s: read as %+v", name, got)
		}
	}
}

func TestCandidateMakesAndEnds(t *testing.T) {
	ctx := context.Background()
	const made = `{"credential":{"user_id":"u1","access":"AK3","secret":"made-secret","status":"active","create_time":"2026-12-01T00:00:00Z","description":""}}`
	f := &identityFake{answers: map[string][2]string{"GET " + keysPath: {"200", keysOf}, "POST " + keysPath: {"201", made},
		"PUT " + keysPath + "/AK3": {"200", made}, "DELETE " + keysPath + "/AK3": {"204", ""}}}
	creds := f.serve(t)
	out, err := candidate().MakeOwnKey(ctx, creds)
	if err != nil || out.KeyID != "AK3" || out.Identity != "u1" || out.Creds.Get("access_key") != "AK3" || out.Creds.Get("secret_key") != "made-secret" ||
		out.Creds.Get("region") != "region-1" || creds.Get("access_key") != "AKPROBE" {
		t.Fatalf("%s of %s, %v", out.KeyID, out.Identity, err)
	}
	f.sent = nil
	if err := errors.Join(candidate().DisableOwnKey(ctx, creds, "AK3"), candidate().EnableOwnKey(ctx, creds, "AK3"), candidate().DeleteOwnKey(ctx, creds, "AK3")); err != nil {
		t.Fatal(err)
	}
	want := []string{"PUT " + keysPath + `/AK3 {"credential":{"status":"inactive"}}`, "PUT " + keysPath + `/AK3 {"credential":{"status":"active"}}`, "DELETE " + keysPath + "/AK3"}
	if fmt.Sprint(f.sent) != fmt.Sprint(want) {
		t.Errorf("sent %v", f.sent)
	}

	// A key never ends itself, and no key is no key.
	f.sent = nil
	for _, id := range []string{"AKPROBE", " AKPROBE ", ""} {
		if candidate().DisableOwnKey(ctx, creds, id) == nil || candidate().DeleteOwnKey(ctx, creds, id) == nil || len(f.sent) != 0 {
			t.Errorf("%q: sent %v", id, f.sent)
		}
	}

	// kind is empty where the cloud may have made a key.
	for name, c := range map[string]struct {
		answer [2]string
		kind   providers.OwnKeyErrorKind
	}{
		"no right":          {[2]string{"403", `{"error":{"code":"IAM.0003","message":"x"}}`}, providers.OwnKeyRightMissing},
		"the limit":         {[2]string{"400", `{"error_code":"IAM.0011"}`}, providers.OwnKeyNothingDone},
		"not published":     {[2]string{"404", `{"error_code":"APIGW.0101"}`}, providers.OwnKeyNothingDone},
		"not accepted":      {[2]string{"401", `{"error_code":"APIGW.0301"}`}, providers.OwnKeyRefused},
		"5xx":               {[2]string{"500", `{"error_code":"IAM.0006"}`}, ""},
		"a proxy's 403":     {[2]string{"403", "<html>made-secret</html>"}, ""},
		"no answer":         {[2]string{"cut", ""}, ""},
		"201 without a key": {[2]string{"201", `{}`}, ""},
		"201 that is cut":   {[2]string{"201", made[:len(made)-9]}, ""},
	} {
		f := &identityFake{answers: map[string][2]string{"GET " + keysPath: {"200", keysOf}, "POST " + keysPath: c.answer}}
		_, err := candidate().MakeOwnKey(ctx, f.serve(t))
		var said *providers.OwnKeyError
		if err == nil || errors.As(err, &said) != (c.kind != "") || said != nil && said.Kind != c.kind {
			t.Errorf("%s: %v", name, err)
		}
		if err != nil && strings.Contains(err.Error(), "made-secret") {
			t.Errorf("%s: the error holds the answer: %v", name, err)
		}
		if n := strings.Count(strings.Join(f.sent, "\n"), "POST"); n != 1 {
			t.Errorf("%s: sent %d calls that make a key", name, n)
		}
	}
}

// TestAnswerToKey: the answer is told as the cloud gave it, status and code.
func TestAnswerToKey(t *testing.T) {
	for want, c := range map[string]struct {
		status int
		body   string
	}{
		"200":            {200, `{"vpcs":[]}`},
		"401 APIGW.0301": {401, `{"error_msg":"ak AKPROBE not exist","error_code":"APIGW.0301"}`},
		"403":            {403, "<html>AKPROBE</html>"},
		"429 APIGW.0308": {429, `{"error_code":"APIGW.0308"}`},
		"503":            {503, `{"error_code":"has spaces and AKPROBE"}`},
	} {
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(c.status)
			_, _ = w.Write([]byte(c.body))
		}))
		orig := endpointFor
		endpointFor = func(string, string, string) string { return srv.URL }
		ok, said, err := candidate().AnswerToKey(context.Background(), probeCreds())
		endpointFor = orig
		srv.Close()
		if err != nil || said != want || ok != (c.status == 200) {
			b, _ := json.Marshal(c.body)
			t.Errorf("%d %s: %v, %q, %v", c.status, b, ok, said, err)
		}
	}
}
