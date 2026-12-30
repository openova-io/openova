package jws

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
)

var (
	keyOnce sync.Once
	keyA    *rsa.PrivateKey
	keyB    *rsa.PrivateKey
)

// testKeys returns two RSA keys made once for the package's tests.
func testKeys(t *testing.T) (*rsa.PrivateKey, *rsa.PrivateKey) {
	t.Helper()
	keyOnce.Do(func() {
		var err error
		if keyA, err = rsa.GenerateKey(rand.Reader, 2048); err == nil {
			keyB, err = rsa.GenerateKey(rand.Reader, 2048)
		}
		if err != nil {
			panic(err)
		}
	})
	return keyA, keyB
}

func pss(t *testing.T, key *rsa.PrivateKey, input []byte) []byte {
	t.Helper()
	d := sha256.Sum256(input)
	sig, err := rsa.SignPSS(rand.Reader, key, crypto.SHA256, d[:], &rsa.PSSOptions{SaltLength: rsa.PSSSaltLengthEqualsHash})
	if err != nil {
		t.Fatal(err)
	}
	return sig
}

// keySigner is a Signer over a key in memory, for the tests only.
type keySigner struct {
	t   *testing.T
	kid string
	key *rsa.PrivateKey
}

func (k keySigner) KeyID() string { return k.kid }
func (k keySigner) Sign(_ context.Context, input []byte) ([]byte, error) {
	return pss(k.t, k.key, input), nil
}

var b64 = base64.RawURLEncoding.EncodeToString

const (
	issuer = "partner.app.ns"
	anchor = "anchor.example"
)

var at = time.Unix(1_700_000_000, 0)

// TestSignDetachedWritesTheStandardHeader checks the header SignDetached writes, the empty
// payload part, and the signature over the base64url form of the body, checked here with the
// public key and without Verify.
func TestSignDetachedWritesTheStandardHeader(t *testing.T) {
	a, _ := testKeys(t)
	body := []byte(`{"Data":{"ConsentId":"c-1"}}`)
	got, err := SignDetached(context.Background(), keySigner{t, "k1", a}, body, issuer, anchor, at)
	if err != nil {
		t.Fatal(err)
	}
	parts := strings.Split(got, ".")
	if len(parts) != 3 || parts[1] != "" {
		t.Fatalf("the signature %q is not detached", got)
	}
	head, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		t.Fatal(err)
	}
	want := `{"alg":"PS256","kid":"k1","typ":"JOSE","cty":"application/json",` +
		`"http://openbanking.org.uk/iat":1700000000,"http://openbanking.org.uk/iss":"partner.app.ns",` +
		`"http://openbanking.org.uk/tan":"anchor.example",` +
		`"crit":["http://openbanking.org.uk/iat","http://openbanking.org.uk/iss","http://openbanking.org.uk/tan"]}`
	if string(head) != want {
		t.Fatalf("header\n got %s\nwant %s", head, want)
	}
	sig, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		t.Fatal(err)
	}
	d := sha256.Sum256([]byte(parts[0] + "." + "eyJEYXRhIjp7IkNvbnNlbnRJZCI6ImMtMSJ9fQ"))
	if err := rsa.VerifyPSS(&a.PublicKey, crypto.SHA256, d[:], sig, &rsa.PSSOptions{SaltLength: rsa.PSSSaltLengthEqualsHash}); err != nil {
		t.Fatalf("the signature is not over header.base64url(body): %v", err)
	}
	if err := Verify(got, body, map[string]*rsa.PublicKey{"k1": &a.PublicKey}, issuer, anchor, []string{Algorithm}, at); err != nil {
		t.Fatalf("Verify refuses what SignDetached made: %v", err)
	}
}

// forge signs header over body with key, as a partner would.
func forge(t *testing.T, key *rsa.PrivateKey, header map[string]any, body []byte) string {
	t.Helper()
	h, err := json.Marshal(header)
	if err != nil {
		t.Fatal(err)
	}
	return b64(h) + ".." + b64(pss(t, key, []byte(b64(h)+"."+b64(body))))
}

func goodHeader() map[string]any {
	return map[string]any{
		"alg": "PS256", "kid": "k1", "typ": "JOSE",
		ClaimIssuedAt: at.Unix(), ClaimIssuer: issuer, ClaimTrustAnchor: anchor,
		"crit": []string{ClaimIssuedAt, ClaimIssuer, ClaimTrustAnchor},
	}
}

// TestVerifyRefuses checks every rule of Verify on its own: each case breaks one rule of a
// signature that is otherwise valid, and names the rule that refuses it.
func TestVerifyRefuses(t *testing.T) {
	a, b := testKeys(t)
	body := []byte(`{"Data":{}}`)
	set := func(k string, v any) func(map[string]any) { return func(h map[string]any) { h[k] = v } }
	drop := func(k string) func(map[string]any) { return func(h map[string]any) { delete(h, k) } }
	cases := []struct {
		name   string
		header func(map[string]any)
		key    *rsa.PrivateKey
		post   func(string) string
		body   string
		algs   []string
		want   string // the rule; "" when it verifies
	}{
		{name: "valid", want: ""},
		{name: "iat at the skew", header: set(ClaimIssuedAt, at.Add(Skew).Unix()), want: ""},
		{name: "iat in the past", header: set(ClaimIssuedAt, at.Add(-time.Hour).Unix()), want: ""},
		{name: "crit in another order", header: set("crit", []string{ClaimTrustAnchor, ClaimIssuedAt, ClaimIssuer}), want: ""},
		{name: "iat past the skew", header: set(ClaimIssuedAt, at.Add(Skew+time.Second).Unix()), want: "iat"},
		{name: "iat a string", header: set(ClaimIssuedAt, "1700000000"), want: "iat"},
		{name: "iat null", header: set(ClaimIssuedAt, nil), want: "iat"},
		{name: "iat 1e30", header: set(ClaimIssuedAt, json.RawMessage(`1e30`)), want: "iat"},
		{name: "iat an exponent in range", header: set(ClaimIssuedAt, json.RawMessage(`1.7e9`)), want: "iat"},
		{name: "iat a fraction", header: set(ClaimIssuedAt, json.RawMessage(`1700000000.5`)), want: "iat"},
		{name: "iat past int64", header: set(ClaimIssuedAt, json.RawMessage(`9223372036854775808`)), want: "iat"},
		{name: "iat negative", header: set(ClaimIssuedAt, json.RawMessage(`-1`)), want: "iat"},
		{name: "iat at the oldest", header: set(ClaimIssuedAt, at.Add(-MaxAge).Unix()), want: ""},
		{name: "iat older than the oldest", header: set(ClaimIssuedAt, at.Add(-MaxAge-time.Second).Unix()), want: "iat"},
		{name: "alg RS256", header: set("alg", "RS256"), want: "alg"},
		{name: "alg none", header: set("alg", "none"), want: "alg"},
		{name: "alg missing", header: drop("alg"), want: "alg"},
		{name: "PS256 not allowed by the profile", algs: []string{"ES256"}, want: "alg"},
		{name: "kid unknown", header: set("kid", "k9"), want: "kid"},
		{name: "kid missing", header: drop("kid"), want: "kid"},
		{name: "kid empty", header: set("kid", ""), want: "kid"},
		{name: "b64 false", header: set("b64", false), want: "b64"},
		{name: "crit without tan", header: set("crit", []string{ClaimIssuedAt, ClaimIssuer}), want: "crit"},
		{name: "crit with another claim", header: set("crit", []string{ClaimIssuedAt, ClaimIssuer, ClaimTrustAnchor, "x"}), want: "crit"},
		{name: "crit repeating a claim", header: set("crit", []string{ClaimIssuedAt, ClaimIssuer, ClaimIssuer}), want: "crit"},
		{name: "crit missing", header: drop("crit"), want: "crit"},
		{name: "crit not a list", header: set("crit", "x"), want: "crit"},
		{name: "tan named but absent", header: drop(ClaimTrustAnchor), want: "crit"},
		{name: "iat named but absent", header: drop(ClaimIssuedAt), want: "crit"},
		{name: "iss of another client", header: set(ClaimIssuer, "other.app.ns"), want: "iss"},
		{name: "iss not a string", header: set(ClaimIssuer, 7), want: "iss"},
		{name: "tan of another anchor", header: set(ClaimTrustAnchor, "other.example"), want: "tan"},
		{name: "another body", body: `{"Data":{"x":1}}`, want: "signature"},
		{name: "another key under the kid", key: b, want: "signature"},
		{name: "a payload carried", post: func(s string) string { return strings.Replace(s, "..", "."+b64(body)+".", 1) }, want: "form"},
		{name: "two parts", post: func(s string) string { return s[:strings.Index(s, "..")] + "." }, want: "form"},
		{name: "no signature", post: func(s string) string { return s[:strings.Index(s, "..")+2] }, want: "form"},
		{name: "a part not base64url", post: func(s string) string { return s + "!" }, want: "form"},
		{name: "a header not JSON", post: func(s string) string { return b64([]byte("[1]")) + s[strings.Index(s, ".."):] }, want: "form"},
	}
	keys := map[string]*rsa.PublicKey{"k1": &a.PublicKey}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			h := goodHeader()
			if c.header != nil {
				c.header(h)
			}
			key := a
			if c.key != nil {
				key = c.key
			}
			compact := forge(t, key, h, body)
			if c.post != nil {
				compact = c.post(compact)
			}
			checked := body
			if c.body != "" {
				checked = []byte(c.body)
			}
			algs := []string{Algorithm}
			if c.algs != nil {
				algs = c.algs
			}
			err := Verify(compact, checked, keys, issuer, anchor, algs, at)
			var je *Error
			switch {
			case c.want == "" && err != nil:
				t.Fatalf("refused: %v", err)
			case c.want != "" && !errors.As(err, &je):
				t.Fatalf("want rule %s, got %v", c.want, err)
			case c.want != "" && je.Rule != c.want:
				t.Fatalf("want rule %s, got %v", c.want, err)
			}
		})
	}
}

// bao stands in for OpenBao's transit engine: it records the call and signs the input with
// the key of version 2, or answers what answer returns.
type bao struct {
	t      *testing.T
	key    *rsa.PrivateKey
	rel    string
	body   map[string]any
	answer func(sig []byte) string
	err    error
}

func (f *bao) Call(_ context.Context, rel string, body, out any) error {
	f.rel = rel
	raw, _ := json.Marshal(body)
	f.body = nil
	if err := json.Unmarshal(raw, &f.body); err != nil {
		return err
	}
	if f.err != nil {
		return f.err
	}
	in, err := base64.StdEncoding.DecodeString(f.body["input"].(string))
	if err != nil {
		return err
	}
	sig := "vault:v2:" + b64(pss(f.t, f.key, in))
	if f.answer != nil {
		sig = f.answer(pss(f.t, f.key, in))
	}
	return json.Unmarshal([]byte(`{"data":{"signature":"`+sig+`","key_version":2}}`), out)
}

// TestTransitSignsThroughOpenBao checks the request Transit sends to the transit engine and
// that the signature it reads back verifies under the public key of the version.
func TestTransitSignsThroughOpenBao(t *testing.T) {
	a, _ := testKeys(t)
	f := &bao{t: t, key: a}
	tr := &Transit{Caller: f, Key: "fingate jws", Version: 2, Kid: "bank-2"}
	body := []byte(`{"Data":{"Status":"AWAU"}}`)
	got, err := SignDetached(context.Background(), tr, body, "bank", anchor, at)
	if err != nil {
		t.Fatal(err)
	}
	if f.rel != "/v1/transit/sign/fingate%20jws/sha2-256" {
		t.Fatalf("path %q", f.rel)
	}
	head := got[:strings.Index(got, "..")]
	want := map[string]any{
		"input":                base64.StdEncoding.EncodeToString([]byte(head + "." + b64(body))),
		"key_version":          float64(2),
		"signature_algorithm":  "pss",
		"salt_length":          "hash",
		"marshaling_algorithm": "jws",
	}
	if !reflect.DeepEqual(f.body, want) {
		t.Fatalf("body\n got %v\nwant %v", f.body, want)
	}
	if err := Verify(got, body, map[string]*rsa.PublicKey{"bank-2": &a.PublicKey}, "bank", anchor, []string{Algorithm}, at); err != nil {
		t.Fatalf("the transit signature does not verify: %v", err)
	}
}

// TestTransitRefusesAnAnswerThatIsNotItsSignature checks that a failed call and an answer that
// is not a signature of the configured key version are errors, never a signature.
func TestTransitRefusesAnAnswerThatIsNotItsSignature(t *testing.T) {
	a, _ := testKeys(t)
	down := errors.New("openbao is down")
	cases := []struct {
		name   string
		err    error
		answer func([]byte) string
	}{
		{name: "the call fails", err: down},
		{name: "another key version", answer: func(s []byte) string { return "vault:v1:" + b64(s) }},
		{name: "a later key version", answer: func(s []byte) string { return "vault:v20:" + b64(s) }},
		{name: "standard base64", answer: func(s []byte) string { return "vault:v2:" + base64.StdEncoding.EncodeToString(s) + "+/" }},
		{name: "no signature", answer: func([]byte) string { return "vault:v2:" }},
		{name: "an empty answer", answer: func([]byte) string { return "" }},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			tr := &Transit{Caller: &bao{t: t, key: a, err: c.err, answer: c.answer}, Key: "k", Version: 2, Kid: "bank-2"}
			sig, err := tr.Sign(context.Background(), []byte("input"))
			if err == nil || sig != nil {
				t.Fatalf("signature %x, error %v", sig, err)
			}
			if c.err != nil && !errors.Is(err, c.err) {
				t.Fatalf("the call's error is lost: %v", err)
			}
		})
	}
}
