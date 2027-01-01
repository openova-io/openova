package aws

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers"
)

// cloudFake answers the token service (GET) and the identity service (POST).
// answers holds, by action, the status and the body; hits counts the calls.
type cloudFake struct {
	arn     string
	mu      sync.Mutex // of calls and forms
	answers map[string][2]string
	calls   []string
	forms   map[string]string
}

func fault(code string) string {
	return `<ErrorResponse xmlns="https://iam.amazonaws.com/doc/2010-05-08/"><Error><Type>Sender</Type><Code>` + code + `</Code><Message>recorded</Message></Error></ErrorResponse>`
}

func (f *cloudFake) record(action, form string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, action)
	f.forms[action] = form
}

// sent is every call that arrived; a handler that cut its answer may still run.
func (f *cloudFake) sent() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

func (f *cloudFake) serve(t *testing.T) *Provider {
	t.Helper()
	f.forms = map[string]string{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.Contains(r.Header.Get("Authorization"), "Credential=") {
			t.Errorf("an unsigned call %s %s", r.Method, r.URL)
		}
		if r.Method == http.MethodGet {
			f.record("GetCallerIdentity", "")
			_, _ = fmt.Fprintf(w, `<GetCallerIdentityResponse xmlns="x"><GetCallerIdentityResult><Arn>%s</Arn></GetCallerIdentityResult></GetCallerIdentityResponse>`, f.arn)
			return
		}
		if err := r.ParseForm(); err != nil {
			t.Error(err)
		}
		if r.URL.RawQuery != "" || r.PostForm.Get("UserName") != "" || !strings.Contains(r.Header.Get("Authorization"), "/us-east-1/iam/") {
			t.Errorf("the call %v names a user, uses the address or signs for another service", r.PostForm)
		}
		action := r.PostForm.Get("Action")
		f.record(action, r.PostForm.Get("AccessKeyId")+" "+r.PostForm.Get("Status"))
		a, ok := f.answers[action]
		if !ok {
			t.Errorf("an unexpected call %s", action)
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
	p := New()
	p.client = srv.Client()
	p.sts, p.iam = func() string { return srv.URL }, func() string { return srv.URL }
	p.now = func() time.Time { return time.Date(2025, 12, 1, 8, 0, 0, 0, time.UTC) }
	return p
}

const twoKeys = `<ListAccessKeysResponse xmlns="x"><ListAccessKeysResult><IsTruncated>false</IsTruncated><AccessKeyMetadata>
<member><UserName>u</UserName><AccessKeyId>KEY1</AccessKeyId><Status>Active</Status><CreateDate>2025-11-01T00:00:00Z</CreateDate></member>
<member><UserName>u</UserName><AccessKeyId>KEY2</AccessKeyId><Status>Inactive</Status><CreateDate>2025-11-02T00:00:00Z</CreateDate></member>
</AccessKeyMetadata></ListAccessKeysResult></ListAccessKeysResponse>`

func lastUsed(at string) string {
	return `<GetAccessKeyLastUsedResponse xmlns="x"><GetAccessKeyLastUsedResult><AccessKeyLastUsed>` + at + `</AccessKeyLastUsed></GetAccessKeyLastUsedResult></GetAccessKeyLastUsedResponse>`
}

func TestInspectOwnKeys(t *testing.T) {
	const user = "arn:aws:iam::000000000000:user/team/u"
	f := &cloudFake{arn: user, answers: map[string][2]string{"ListAccessKeys": {"200", twoKeys},
		"GetAccessKeyLastUsed": {"200", lastUsed("<LastUsedDate>2025-11-30T10:01:00Z</LastUsedDate>")}}}
	got, err := f.serve(t).InspectOwnKeys(context.Background(), fixtureCreds())
	if err != nil || got.User != "u" || len(got.Keys) != 2 || !got.Keys[0].Active || got.Keys[1].Active || got.Keys[1].ID != "KEY2" ||
		!got.Keys[0].LastUsedAt.Equal(time.Date(2025, 11, 30, 10, 1, 0, 0, time.UTC)) {
		t.Fatalf("%+v, %v", got, err)
	}

	// A last use that is not there is unread, never a time and never "unused".
	for name, a := range map[string][2]string{
		"never used": {"200", lastUsed("<ServiceName>N/A</ServiceName>")},
		"no answer":  {"200", "<GetAccessKeyLastUsedResponse/>"},
		"throttled":  {"400", fault("Throttling")},
		"no time":    {"200", lastUsed("<LastUsedDate>yesterday</LastUsedDate>")},
		"refused":    {"403", fault("AccessDenied")},
		"5xx":        {"503", ""},
		"cut":        {"cut", ""},
	} {
		f := &cloudFake{arn: user, answers: map[string][2]string{"ListAccessKeys": {"200", twoKeys}, "GetAccessKeyLastUsed": a}}
		got, err := f.serve(t).InspectOwnKeys(context.Background(), fixtureCreds())
		if err != nil || len(got.Keys) != 2 || !got.Keys[0].LastUsedAt.IsZero() || got.Keys[0].LastUsedUnread == "" {
			t.Fatalf("%s: %+v, %v", name, got, err)
		}
		if (got.Keys[0].LastUsedUnread == providers.NoUseReported) != (name == "never used") {
			t.Errorf("%s: %q", name, got.Keys[0].LastUsedUnread)
		}
	}

	for name, arn := range map[string]string{
		"root":           "arn:aws:iam::000000000000:root",
		"role session":   "arn:aws:sts::000000000000:assumed-role/r/user/u",
		"federated user": "arn:aws:sts::000000000000:federated-user/u",
	} {
		f := &cloudFake{arn: arn}
		_, err := f.serve(t).InspectOwnKeys(context.Background(), fixtureCreds())
		var said *providers.OwnKeyError
		if !errors.As(err, &said) || said.Kind != providers.OwnKeyUnsuitable || len(f.sent()) != 1 {
			t.Errorf("%s: %v after %v", name, err, f.sent())
		}
	}

	for name, list := range map[string]string{
		"a state that is not known": strings.Replace(twoKeys, "Inactive", "Expired", 1),
		"no key":                    `<ListAccessKeysResponse><ListAccessKeysResult/></ListAccessKeysResponse>`,
		"cut off without a marker":  strings.Replace(twoKeys, "<IsTruncated>false", "<IsTruncated>true", 1),
		"no answer of the service":  "<html/>",
	} {
		f := &cloudFake{arn: user, answers: map[string][2]string{"ListAccessKeys": {"200", list},
			"GetAccessKeyLastUsed": {"200", lastUsed("")}}}
		if got, err := f.serve(t).InspectOwnKeys(context.Background(), fixtureCreds()); err == nil {
			t.Errorf("%s: read as %+v", name, got)
		}
	}
}

// TestAnswerToKey: the answer is told as the cloud gave it, status and code.
func TestAnswerToKey(t *testing.T) {
	for want, body := range map[string]string{
		"200":                      "<GetCallerIdentityResponse/>",
		"403 InvalidClientTokenId": fault("InvalidClientTokenId"),
		"403 AccessDenied":         fault("AccessDenied"),
		"403":                      "<html>a proxy</html>",
		"500":                      fault("a code with spaces"),
	} {
		var status int
		_, _ = fmt.Sscan(want, &status)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(status)
			_, _ = w.Write([]byte(body))
		}))
		p := New()
		p.sts = func() string { return srv.URL }
		ok, said, err := p.AnswerToKey(context.Background(), fixtureCreds())
		srv.Close()
		if err != nil || said != want || ok != (status == 200) {
			t.Errorf("%s: %v, %q, %v", want, ok, said, err)
		}
		if _, said, err := p.AnswerToKey(context.Background(), fixtureCreds()); err == nil || said != "" {
			t.Errorf("no answer: %q, %v", said, err)
		}
	}
}

// TestAnswerToCall: each kind is one read at its own service, signed for it, and
// the code of a refusal is read from the place where that service puts it.
func TestAnswerToCall(t *testing.T) {
	for kind, c := range map[string]struct{ service, query, off string }{
		"identity": {"sts", "Action=GetCallerIdentity&Version=2011-06-15", fault("InvalidClientTokenId")},
		"machines": {"ec2", "Action=DescribeRegions&Version=2016-11-15", `<Response><Errors><Error><Code>AuthFailure</Code><Message>recorded</Message></Error></Errors><RequestID>r</RequestID></Response>`},
		"storage":  {"s3", "", `<Error><Code>InvalidAccessKeyId</Code><Message>recorded</Message></Error>`},
	} {
		for _, status := range []int{200, 403, 500} {
			var sent []string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				sent = append(sent, r.Method+" "+r.URL.RawQuery)
				if r.URL.Path != "/" || !strings.Contains(r.Header.Get("Authorization"), "/us-east-1/"+c.service+"/aws4_request") ||
					(r.Header.Get("X-Amz-Content-Sha256") != "") != (kind == "storage") {
					t.Errorf("%s: %s signed as %q", kind, r.URL, r.Header.Get("Authorization"))
				}
				w.WriteHeader(status)
				if status == 403 {
					_, _ = w.Write([]byte(c.off))
				}
			}))
			wrong := func() string { t.Errorf("%s asks another service", kind); return "" }
			p := New()
			p.iam, p.sts, p.s3, p.ec2 = wrong, wrong, wrong, func(string) string { return wrong() }
			base := func() string { return srv.URL }
			switch kind {
			case "identity":
				p.sts = base
			case "machines":
				p.ec2 = func(string) string { return srv.URL }
			default:
				p.s3 = base
			}
			ok, said, err := p.AnswerToCall(context.Background(), fixtureCreds(), kind)
			srv.Close()
			want := fmt.Sprint(status)
			if status == 403 {
				want = map[string]string{"identity": "403 InvalidClientTokenId", "machines": "403 AuthFailure", "storage": "403 InvalidAccessKeyId"}[kind]
			}
			if err != nil || ok != (status == 200) || said != want || len(sent) != 1 || sent[0] != "GET "+c.query {
				t.Errorf("%s, status %d: %v, %q, %v after %v", kind, status, ok, said, err, sent)
			}
			if _, _, err := p.AnswerToCall(context.Background(), fixtureCreds(), kind); err == nil {
				t.Errorf("%s: no answer is taken for one", kind)
			}
		}
	}
	if _, _, err := New().AnswerToCall(context.Background(), fixtureCreds(), "database"); err == nil {
		t.Error("a kind that is not known is taken")
	}
}

// TestIdentityAddress: one address for every key, and none without a key.
func TestIdentityAddress(t *testing.T) {
	if got, err := New().IdentityAddress(fixtureCreds()); err != nil || got != "https://iam.amazonaws.com" {
		t.Errorf("%q, %v", got, err)
	}
	if got, err := New().IdentityAddress(providers.ProviderCreds{}); err == nil {
		t.Errorf("without a key: %q", got)
	}
}

func TestMakeOwnKey(t *testing.T) {
	const made = `<CreateAccessKeyResponse xmlns="x"><CreateAccessKeyResult><AccessKey><UserName>u</UserName><AccessKeyId>KEY2</AccessKeyId>` +
		`<Status>Active</Status><SecretAccessKey>made-secret</SecretAccessKey></AccessKey></CreateAccessKeyResult></CreateAccessKeyResponse>`
	f := &cloudFake{answers: map[string][2]string{"CreateAccessKey": {"200", made}}}
	in := fixtureCreds()
	in.Raw["other"] = "kept"
	out, err := f.serve(t).MakeOwnKey(context.Background(), in)
	if err != nil || out.KeyID != "KEY2" || out.Creds.Get(credAccessKey) != "KEY2" || out.Creds.Get(credSecretKey) != "made-secret" || out.Creds.Get("other") != "kept" {
		t.Fatalf("%+v, %v", out.KeyID, err)
	}
	if in.Raw[credAccessKey] == "KEY2" {
		t.Fatal("the key that signs was changed")
	}

	// kind is empty where the cloud may have made a key.
	for name, tc := range map[string]struct {
		answer [2]string
		kind   providers.OwnKeyErrorKind
	}{
		"right":             {[2]string{"403", fault("AccessDenied")}, providers.OwnKeyRightMissing},
		"limit":             {[2]string{"409", fault("LimitExceeded")}, providers.OwnKeyLimitReached},
		"refused key":       {[2]string{"403", fault("InvalidClientTokenId")}, providers.OwnKeyRefused},
		"throttled":         {[2]string{"400", fault("Throttling")}, providers.OwnKeyNothingDone},
		"5xx":               {[2]string{"500", fault("ServiceFailure")}, ""},
		"no answer":         {[2]string{"cut", ""}, ""},
		"a proxy's 403":     {[2]string{"403", "<html>made-secret</html>"}, ""},
		"200 without a key": {[2]string{"200", "<CreateAccessKeyResponse/>"}, ""},
		"200 that is cut":   {[2]string{"200", made[:len(made)-40]}, ""},
	} {
		f := &cloudFake{answers: map[string][2]string{"CreateAccessKey": tc.answer}}
		_, err := f.serve(t).MakeOwnKey(context.Background(), fixtureCreds())
		var said *providers.OwnKeyError
		if err == nil || errors.As(err, &said) != (tc.kind != "") || (said != nil && said.Kind != tc.kind) {
			t.Errorf("%s: %v", name, err)
		}
		if err != nil && strings.Contains(err.Error(), "made-secret") {
			t.Errorf("%s: the error holds the answer: %v", name, err)
		}
		if len(f.sent()) != 1 {
			t.Errorf("%s: sent %v; a call that makes a key goes out once", name, f.sent())
		}
	}
}

func TestOwnKeyStateAndDelete(t *testing.T) {
	ctx := context.Background()
	ok := map[string][2]string{"UpdateAccessKey": {"200", "<UpdateAccessKeyResponse/>"}, "DeleteAccessKey": {"200", "<DeleteAccessKeyResponse/>"}}
	f := &cloudFake{answers: ok}
	p := f.serve(t)
	if err := p.DisableOwnKey(ctx, fixtureCreds(), "KEY1"); err != nil || f.forms["UpdateAccessKey"] != "KEY1 Inactive" {
		t.Fatalf("%v %v", f.forms, err)
	}
	if err := p.EnableOwnKey(ctx, fixtureCreds(), "KEY1"); err != nil || f.forms["UpdateAccessKey"] != "KEY1 Active" {
		t.Fatalf("%v %v", f.forms, err)
	}
	if err := p.DeleteOwnKey(ctx, fixtureCreds(), "KEY1"); err != nil || f.forms["DeleteAccessKey"] != "KEY1 " {
		t.Fatalf("%v %v", f.forms, err)
	}

	// A key never ends itself, and no key is no key.
	f = &cloudFake{}
	p = f.serve(t)
	signer := fixtureCreds().Get(credAccessKey)
	for _, id := range []string{signer, " " + signer + " ", ""} {
		if p.DisableOwnKey(ctx, fixtureCreds(), id) == nil || p.DeleteOwnKey(ctx, fixtureCreds(), id) == nil || len(f.sent()) != 0 {
			t.Errorf("%q: sent %v", id, f.sent())
		}
	}

	f = &cloudFake{answers: map[string][2]string{"DeleteAccessKey": {"404", fault("NoSuchEntity")}}}
	var said *providers.OwnKeyError
	if err := f.serve(t).DeleteOwnKey(ctx, fixtureCreds(), "KEY9"); !errors.As(err, &said) || said.Kind != providers.OwnKeyGone {
		t.Errorf("a key of another user: %v", err)
	}
}
