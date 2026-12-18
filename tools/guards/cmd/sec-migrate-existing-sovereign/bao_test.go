package main

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// fakeBao answers OpenBao API paths from a table keyed by "METHOD path" (path without the
// /v1/ prefix) and records every call with its body and token.
type fakeBao struct {
	t      *testing.T
	routes map[string]func(body map[string]any) (int, string)
	calls  []string
	bodies []map[string]any
	tokens []string
}

func newFakeBao(t *testing.T) (*fakeBao, *bao) {
	t.Helper()
	f := &fakeBao{t: t, routes: map[string]func(map[string]any) (int, string){}}
	srv := httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(srv.Close)
	return f, &bao{base: srv.URL, hc: srv.Client()}
}

func (f *fakeBao) serve(w http.ResponseWriter, r *http.Request) {
	key := r.Method + " " + strings.TrimPrefix(r.URL.Path, "/v1/")
	f.calls = append(f.calls, key)
	f.tokens = append(f.tokens, r.Header.Get("X-Vault-Token"))
	data, _ := io.ReadAll(r.Body)
	var body map[string]any
	if len(bytes.TrimSpace(data)) > 0 {
		if err := json.Unmarshal(data, &body); err != nil {
			f.t.Errorf("%s: body is not JSON: %v", key, err)
		}
	}
	f.bodies = append(f.bodies, body)
	h, ok := f.routes[key]
	if !ok {
		w.WriteHeader(http.StatusNotFound)
		_, _ = io.WriteString(w, `{"errors":[]}`)
		return
	}
	code, out := h(body)
	w.WriteHeader(code)
	_, _ = io.WriteString(w, out)
}

func (f *fakeBao) on(key string, code int, out string) {
	f.routes[key] = func(map[string]any) (int, string) { return code, out }
}

func (f *fakeBao) count(key string) int {
	n := 0
	for _, c := range f.calls {
		if c == key {
			n++
		}
	}
	return n
}

func xorB64(a, b string) string {
	out := make([]byte, len(a))
	for i := range a {
		out[i] = a[i] ^ b[i]
	}
	return base64.RawStdEncoding.EncodeToString(out)
}

func TestGenerateRootXorsTheEncodedTokenWithTheOneTimePassword(t *testing.T) {
	const otp = "0123456789abcdefghijklmnopqrstuv"
	const root = "s.ROOTROOTROOTROOTROOTROOTROOTRO"
	f, b := newFakeBao(t)
	f.on("DELETE sys/generate-root/attempt", 204, "")
	f.on("PUT sys/generate-root/attempt", 200, `{"nonce":"n1","otp":"`+otp+`"}`)
	n := 0
	f.routes["PUT sys/generate-root/update"] = func(body map[string]any) (int, string) {
		n++
		if body["nonce"] != "n1" {
			t.Errorf("update nonce = %v, want n1", body["nonce"])
		}
		if n < 2 {
			return 200, `{"complete":false}`
		}
		return 200, `{"complete":true,"encoded_token":"` + xorB64(root, otp) + `=="}`
	}
	got, err := b.generateRoot([]string{"k1", "k2", "k3"})
	if err != nil {
		t.Fatal(err)
	}
	if got != root {
		t.Fatalf("root token = %q, want %q", got, root)
	}
	if n != 2 {
		t.Fatalf("update called %d times, want 2 (it stops once complete)", n)
	}
	if f.count("DELETE sys/generate-root/attempt") != 1 {
		t.Fatalf("calls %v: want one cancel of a stale attempt before the start", f.calls)
	}
}

func TestGenerateRootRefusesAnEncodedTokenOfAnotherLength(t *testing.T) {
	f, b := newFakeBao(t)
	f.on("PUT sys/generate-root/attempt", 200, `{"nonce":"n1","otp":"abcd"}`)
	f.on("PUT sys/generate-root/update", 200, `{"complete":true,"encoded_token":"`+xorB64("abc", "abc")+`"}`)
	_, err := b.generateRoot([]string{"k1"})
	if err == nil || !strings.Contains(err.Error(), "encoded root token has 3 bytes, the one-time password 4") {
		t.Fatalf("err = %v", err)
	}
}

func TestGenerateRootCancelsWhenTheKeysDoNotComplete(t *testing.T) {
	f, b := newFakeBao(t)
	f.on("DELETE sys/generate-root/attempt", 204, "")
	f.on("PUT sys/generate-root/attempt", 200, `{"nonce":"n1","otp":"abcd"}`)
	f.on("PUT sys/generate-root/update", 200, `{"complete":false}`)
	_, err := b.generateRoot([]string{"k1", "k2"})
	if err == nil || !strings.Contains(err.Error(), "the 2 unseal keys of the Secret did not complete") {
		t.Fatalf("err = %v", err)
	}
	if f.count("DELETE sys/generate-root/attempt") != 2 {
		t.Fatalf("calls %v: the failed attempt must be cancelled", f.calls)
	}
}

func TestGenerateRootNeedsANonceAndAOneTimePassword(t *testing.T) {
	f, b := newFakeBao(t)
	f.on("PUT sys/generate-root/attempt", 200, `{"nonce":"n1"}`)
	_, err := b.generateRoot([]string{"k1"})
	if err == nil || !strings.Contains(err.Error(), "no generate-root attempt with a one-time password") {
		t.Fatalf("err = %v", err)
	}
	if f.count("PUT sys/generate-root/update") != 0 {
		t.Fatal("no key may be sent without an attempt")
	}
}

func TestTokenCallsCarryTheTokenHeader(t *testing.T) {
	f, b := newFakeBao(t)
	b.token = "tok-1"
	f.on("GET auth/token/lookup-self", 200, `{"data":{"ttl":3600}}`)
	f.on("POST auth/token/create-orphan", 200, `{"auth":{"client_token":"orphan-1"}}`)
	f.on("POST auth/token/revoke-self", 204, "")
	ttl, err := b.lookupTTL()
	if err != nil || ttl != 3600 {
		t.Fatalf("lookupTTL = %d, %v", ttl, err)
	}
	tok, err := b.createOrphan("24h")
	if err != nil || tok != "orphan-1" {
		t.Fatalf("createOrphan = %q, %v", tok, err)
	}
	body := f.bodies[1]
	if body["ttl"] != "24h" || body["display_name"] != "sec-170-migrate" || body["renewable"] != false {
		t.Fatalf("create-orphan body = %v", body)
	}
	if pol, _ := body["policies"].([]any); len(pol) != 1 || pol[0] != "root" {
		t.Fatalf("create-orphan policies = %v", body["policies"])
	}
	if err := b.revokeSelf(); err != nil {
		t.Fatal(err)
	}
	for i, tk := range f.tokens {
		if tk != "tok-1" {
			t.Fatalf("call %s carried token %q", f.calls[i], tk)
		}
	}
}

func TestCreateOrphanNeedsAClientToken(t *testing.T) {
	f, b := newFakeBao(t)
	f.on("POST auth/token/create-orphan", 200, `{"auth":{}}`)
	if _, err := b.createOrphan("1h"); err == nil || !strings.Contains(err.Error(), "no client token") {
		t.Fatalf("err = %v", err)
	}
}

func TestAnErrorAnswerIsAnAPIError(t *testing.T) {
	f, b := newFakeBao(t)
	f.on("POST auth/token/revoke-self", 403, `{"errors":["permission denied"]}`)
	err := b.revokeSelf()
	if !isForbidden(err) {
		t.Fatalf("err = %v, want a 403 apiError", err)
	}
	if isNotFound(err) {
		t.Fatal("a 403 is not a 404")
	}
	f.on("GET auth/token/lookup-self", 200, `not json`)
	if _, err := b.lookupTTL(); err == nil || !strings.Contains(err.Error(), "answer is not JSON") {
		t.Fatalf("err = %v", err)
	}
}

func TestPutPolicyReadsThePolicyBack(t *testing.T) {
	f, b := newFakeBao(t)
	f.on("PUT sys/policies/acl/p", 204, "")
	f.on("GET sys/policies/acl/p", 200, `{"data":{"policy":"path \"a\" {}"}}`)
	if err := b.putPolicy("p", `path "a" {}`); err != nil {
		t.Fatal(err)
	}
	if f.bodies[0]["policy"] != `path "a" {}` {
		t.Fatalf("put body = %v", f.bodies[0])
	}
	if err := b.putPolicy("p", `path "b" {}`); err == nil || !strings.Contains(err.Error(), "reads back with other text") {
		t.Fatalf("err = %v", err)
	}
}

func TestKVKeysListsTwoLevels(t *testing.T) {
	f, b := newFakeBao(t)
	f.on("LIST secret/metadata/", 200, `{"data":{"keys":["b","a/","gone/"]}}`)
	f.on("LIST secret/metadata/a/", 200, `{"data":{"keys":["y","x/"]}}`)
	got, err := b.kvKeys("secret")
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"a/", "a/x/", "a/y", "b", "gone/"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("kvKeys = %v, want %v", got, want)
	}
}

func TestKVKeysOfAnEmptyMountIsEmpty(t *testing.T) {
	_, b := newFakeBao(t)
	got, err := b.kvKeys("secret")
	if err != nil || got == nil || len(got) != 0 {
		t.Fatalf("kvKeys = %#v, %v", got, err)
	}
}

func TestKVKeysFailsOnAnotherError(t *testing.T) {
	f, b := newFakeBao(t)
	f.on("LIST secret/metadata/", 200, `{"data":{"keys":["a/"]}}`)
	f.on("LIST secret/metadata/a/", 500, `boom`)
	if _, err := b.kvKeys("secret"); err == nil || !strings.Contains(err.Error(), "HTTP 500") {
		t.Fatalf("err = %v", err)
	}
}

func TestUnsealMigrateStopsWhenUnsealed(t *testing.T) {
	f, b := newFakeBao(t)
	n := 0
	f.routes["PUT sys/unseal"] = func(body map[string]any) (int, string) {
		n++
		if body["migrate"] != true {
			t.Errorf("unseal body %v has no migrate", body)
		}
		if n < 2 {
			return 200, `{"sealed":true}`
		}
		return 200, `{"sealed":false}`
	}
	if err := b.unsealMigrate([]string{"k1", "k2", "k3"}); err != nil {
		t.Fatal(err)
	}
	if n != 2 {
		t.Fatalf("unseal called %d times, want 2", n)
	}
	f.on("PUT sys/unseal", 200, `{"sealed":true}`)
	if err := b.unsealMigrate([]string{"k1"}); err == nil || !strings.Contains(err.Error(), "did not unseal the server") {
		t.Fatalf("err = %v", err)
	}
}

// The answers below carry their fields under "data", as OpenBao 2.7 writes them
// (vault/logical_system_rotate.go, handleRotateUpdate and handleRotateVerifyPut).
func TestRotateStartAsksVerificationAndReturnsOneEncryptedKey(t *testing.T) {
	f, b := newFakeBao(t)
	f.on("POST sys/rotate/recovery/init", 200, `{"data":{"started":true,"nonce":"r1"}}`)
	n := 0
	f.routes["POST sys/rotate/recovery/update"] = func(body map[string]any) (int, string) {
		n++
		if body["nonce"] != "r1" {
			t.Errorf("update nonce = %v", body["nonce"])
		}
		if n < 2 {
			return 200, `{"data":{"complete":false}}`
		}
		return 200, `{"data":{"complete":true,"nonce":"r1","verification_required":true,"verification_nonce":"v1","keys_base64":["ENC"]}}`
	}
	st, err := b.rotateStart([]string{"k1", "k2"}, "PGPKEY")
	if err != nil {
		t.Fatal(err)
	}
	if len(st.Keys) != 1 || st.Keys[0] != "ENC" || st.VerificationNonce != "v1" {
		t.Fatalf("rotation = %+v", st)
	}
	var first map[string]any
	for i, c := range f.calls {
		if c == "POST sys/rotate/recovery/init" {
			first = f.bodies[i]
		}
	}
	if first["secret_shares"] != float64(1) || first["secret_threshold"] != float64(1) || first["require_verification"] != true {
		t.Fatalf("init body = %v", first)
	}
	if keys, _ := first["pgp_keys"].([]any); len(keys) != 1 || keys[0] != "PGPKEY" {
		t.Fatalf("init pgp_keys = %v", first["pgp_keys"])
	}
}

func TestRotateStartRefusesMoreThanOneKeyAndAMissingVerification(t *testing.T) {
	f, b := newFakeBao(t)
	f.on("POST sys/rotate/recovery/init", 200, `{"data":{"nonce":"r1"}}`)
	f.on("POST sys/rotate/recovery/update", 200, `{"data":{"complete":true,"verification_nonce":"v1","keys_base64":["a","b"]}}`)
	if _, err := b.rotateStart([]string{"k1"}, "P"); err == nil || !strings.Contains(err.Error(), "returned 2 recovery keys, not 1") {
		t.Fatalf("err = %v", err)
	}
	f.on("POST sys/rotate/recovery/update", 200, `{"data":{"complete":true,"keys_base64":["a"]}}`)
	if _, err := b.rotateStart([]string{"k1"}, "P"); err == nil || !strings.Contains(err.Error(), "asks no verification") {
		t.Fatalf("err = %v", err)
	}
}

func TestRotateStartNeedsANonceAndCompletion(t *testing.T) {
	f, b := newFakeBao(t)
	f.on("POST sys/rotate/recovery/init", 200, `{"data":{}}`)
	if _, err := b.rotateStart([]string{"k1"}, "P"); err == nil || !strings.Contains(err.Error(), "no recovery-key rotation") {
		t.Fatalf("err = %v", err)
	}
	f.on("POST sys/rotate/recovery/init", 200, `{"data":{"nonce":"r1"}}`)
	f.on("POST sys/rotate/recovery/update", 200, `{"data":{"complete":false}}`)
	if _, err := b.rotateStart([]string{"k1", "k2"}, "P"); err == nil || !strings.Contains(err.Error(), "the 2 keys did not complete") {
		t.Fatalf("err = %v", err)
	}
	// An answer at the top level, as the earlier code of this tool read it, is no rotation.
	f.on("POST sys/rotate/recovery/init", 200, `{"nonce":"r1"}`)
	if _, err := b.rotateStart([]string{"k1"}, "P"); err == nil || !strings.Contains(err.Error(), "no recovery-key rotation") {
		t.Fatalf("err = %v", err)
	}
}

func TestRotateVerifyStatusAndCancel(t *testing.T) {
	f, b := newFakeBao(t)
	f.routes["POST sys/rotate/recovery/verify"] = func(body map[string]any) (int, string) {
		if body["key"] != "abcd" || body["nonce"] != "v1" {
			return 400, `{"errors":["rotation verification failed; incorrect key shares supplied"]}`
		}
		return 200, `{"data":{"complete":true,"nonce":"v1"}}`
	}
	if err := b.rotateVerify("abcd", "v1"); err != nil {
		t.Fatal(err)
	}
	if err := b.rotateVerify("ffff", "v1"); err == nil {
		t.Fatal("a refused verification passed")
	}
	f.on("POST sys/rotate/recovery/verify", 200, `{"data":{"complete":false}}`)
	if err := b.rotateVerify("abcd", "v1"); err == nil || !strings.Contains(err.Error(), "did not complete") {
		t.Fatalf("err = %v", err)
	}
	f.on("GET sys/rotate/recovery/init", 200, `{"data":{"started":true,"nonce":"r1","verification_nonce":"v1"}}`)
	st, err := b.rotateStatus()
	if err != nil || !st.Started || st.Nonce != "r1" || st.VerificationNonce != "v1" {
		t.Fatalf("status = %+v, %v", st, err)
	}
	f.on("DELETE sys/rotate/recovery/init", 204, "")
	if err := b.rotateCancel(); err != nil || f.count("DELETE sys/rotate/recovery/init") != 1 {
		t.Fatalf("cancel: %v", err)
	}
	if isRefusedKey(nil) || !isRefusedKey(errors.New("400: recovery key verification failed: x")) {
		t.Fatal("isRefusedKey")
	}
}

func TestStreamCopiesTheBodyAndRefusesNon200(t *testing.T) {
	f, b := newFakeBao(t)
	b.token = "t"
	f.on("GET sys/storage/raft/snapshot", 200, "SNAPDATA")
	var buf bytes.Buffer
	if err := b.stream("sys/storage/raft/snapshot", &buf); err != nil || buf.String() != "SNAPDATA" {
		t.Fatalf("stream = %q, %v", buf.String(), err)
	}
	f.on("GET sys/storage/raft/snapshot", 204, "")
	if err := b.stream("sys/storage/raft/snapshot", &buf); err == nil || !strings.Contains(err.Error(), "HTTP 204") {
		t.Fatalf("err = %v", err)
	}
}
