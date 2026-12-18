package main

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

func TestRandomTokenDrawsTheAlphabetWithoutBias(t *testing.T) {
	src := make([]byte, 64)
	for i := range src {
		src[i] = byte(i)
	}
	src[0], src[1] = 248, 255 // thrown away
	got, err := randomToken(bytes.NewReader(src), 10)
	if err != nil {
		t.Fatal(err)
	}
	if want := tokenAlphabet[2:12]; got != want {
		t.Fatalf("randomToken = %q, want %q", got, want)
	}
	if _, err := randomToken(bytes.NewReader(src[:10]), 10); err == nil {
		t.Fatal("a short random source must be an error")
	}
	long := bytes.Repeat([]byte{61, 0}, 64)
	got, err = randomToken(bytes.NewReader(long), 64)
	if err != nil || len(got) != 64 || strings.Trim(got, tokenAlphabet) != "" {
		t.Fatalf("randomToken(64) = %q, %v", got, err)
	}
}

func TestKeyIDAndStanza(t *testing.T) {
	key := bytes.Repeat([]byte{7}, 32)
	sum := sha256.Sum256([]byte("BwcHBwcHBwcHBwcHBwcHBwcHBwcHBwcHBwcHBwcHBwc="))
	want := hex.EncodeToString(sum[:])[:16]
	if got := keyID(key); got != want {
		t.Fatalf("keyID = %q, want %q", got, want)
	}
	st := sealStanza("abc")
	if !strings.Contains(st, `seal "static"`) || !strings.Contains(st, `current_key_id = "abc"`) || !strings.Contains(st, "file:///openbao/seal/openbao-seal-abc.key") {
		t.Fatalf("stanza = %q", st)
	}
}

func TestSetTopLevelKey(t *testing.T) {
	for _, c := range []struct{ in, want string }{
		{"", "secrets-encryption: true\n"},
		{"a: 1\n", "a: 1\nsecrets-encryption: true\n"},
		{"a: 1\nsecrets-encryption: false\nb: 2", "a: 1\nsecrets-encryption: true\nb: 2\n"},
		{"  secrets-encryption: false\n", "  secrets-encryption: false\nsecrets-encryption: true\n"},
	} {
		got, err := setTopLevelKey(c.in, "secrets-encryption", "true")
		if err != nil || got != c.want {
			t.Fatalf("setTopLevelKey(%q) = %q, %v; want %q", c.in, got, err, c.want)
		}
	}
	for _, in := range []string{"token: |\n  abc\n", "token:\n  - a\n", "token: a\n  b\n"} {
		if _, err := setTopLevelKey(in, "token", "x"); err == nil {
			t.Fatalf("setTopLevelKey(%q) must refuse a value over several lines", in)
		}
	}
	if !topLevelKey("a: 1\ntoken: x\n", "token") || topLevelKey("a: 1\n  token: x\n", "token") {
		t.Fatal("topLevelKey reads column 0 only")
	}
}

func TestSetEnvToken(t *testing.T) {
	for _, c := range []struct{ in, want string }{
		{"", "K3S_TOKEN='n'\n"},
		{"A=1", "A=1\nK3S_TOKEN='n'\n"},
		{"A=1\nK3S_TOKEN='o'\nB=2\n", "A=1\nK3S_TOKEN='n'\nB=2\n"},
	} {
		if got := setEnvToken(c.in, "n"); got != c.want {
			t.Fatalf("setEnvToken(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

func TestSetUnitFlags(t *testing.T) {
	in := "ExecStart=/usr/local/bin/k3s server \\\n  '--token=old' \\\n  '--agent-token=olda' \\\n"
	got, err := setUnitFlags(in, map[string]string{"token": "n", "agent-token": "na"})
	if err != nil || got != "ExecStart=/usr/local/bin/k3s server \\\n  '--token=n' \\\n  '--agent-token=na' \\\n" {
		t.Fatalf("setUnitFlags = %q, %v", got, err)
	}
	if _, err := setUnitFlags(in, map[string]string{"token": "n"}); err == nil || !strings.Contains(err.Error(), "--agent-token") {
		t.Fatalf("an agent unit with --agent-token must be refused, got %v", err)
	}
	if _, err := setUnitFlags("k3s agent '--token' 'old'\n", map[string]string{"token": "n"}); err == nil {
		t.Fatal("the separate-argument form must be refused")
	}
	same, err := setUnitFlags("k3s server\n", map[string]string{"token": "n"})
	if err != nil || same != "k3s server\n" {
		t.Fatalf("a unit without flags must stay as it is: %q, %v", same, err)
	}
}

func etcdSnapshot(body []byte) []byte {
	sum := sha256.Sum256(body)
	return append(append([]byte{}, body...), sum[:]...)
}

func zipOf(t *testing.T, files map[string][]byte) []byte {
	t.Helper()
	var b bytes.Buffer
	zw := zip.NewWriter(&b)
	for n, d := range files {
		w, err := zw.Create(n)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write(d); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

func TestVerifyEtcdSnapshot(t *testing.T) {
	good := etcdSnapshot(bytes.Repeat([]byte{1}, 1024))
	if err := verifyEtcdSnapshot("s", good); err != nil {
		t.Fatal(err)
	}
	bad := append([]byte{}, good...)
	bad[0] = 2
	short := etcdSnapshot(bytes.Repeat([]byte{1}, 100))
	for name, data := range map[string][]byte{"altered": bad, "short": short, "untrailed": bytes.Repeat([]byte{1}, 1024)} {
		if err := verifyEtcdSnapshot(name, data); err == nil {
			t.Fatalf("snapshot %s must be refused", name)
		}
	}
	if err := verifyEtcdSnapshot("s.zip", zipOf(t, map[string][]byte{"s": good})); err != nil {
		t.Fatal(err)
	}
	if err := verifyEtcdSnapshot("s.zip", zipOf(t, map[string][]byte{"s": bad})); err == nil {
		t.Fatal("an altered snapshot in a zip must be refused")
	}
	if err := verifyEtcdSnapshot("s.zip", zipOf(t, map[string][]byte{"a": good, "b": good})); err == nil {
		t.Fatal("a zip of two files must be refused")
	}
	if err := verifyEtcdSnapshot("s.zip", good); err == nil {
		t.Fatal("a .zip that is no zip must be refused")
	}
}

func raftSnapshot(t *testing.T, files map[string]string, sums string) []byte {
	t.Helper()
	var b bytes.Buffer
	gz := gzip.NewWriter(&b)
	tw := tar.NewWriter(gz)
	add := func(name, data string) {
		if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o600, Size: int64(len(data))}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(data)); err != nil {
			t.Fatal(err)
		}
	}
	for _, n := range []string{"meta.json", "state.bin"} {
		if d, ok := files[n]; ok {
			add(n, d)
		}
	}
	if sums != "" {
		add("SHA256SUMS", sums)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

func hexSum(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

func TestVerifyRaftSnapshot(t *testing.T) {
	files := map[string]string{"meta.json": "{}", "state.bin": "raft"}
	sums := fmt.Sprintf("%s  meta.json\n%s  state.bin\n", hexSum("{}"), hexSum("raft"))
	if err := verifyRaftSnapshot(bytes.NewReader(raftSnapshot(t, files, sums))); err != nil {
		t.Fatal(err)
	}
	cases := map[string][]byte{
		"no sums":        raftSnapshot(t, files, ""),
		"state altered":  raftSnapshot(t, map[string]string{"meta.json": "{}", "state.bin": "other"}, sums),
		"state unlisted": raftSnapshot(t, files, fmt.Sprintf("%s  meta.json\n", hexSum("{}"))),
		"not gzip":       []byte("plain"),
	}
	for name, data := range cases {
		if err := verifyRaftSnapshot(bytes.NewReader(data)); err == nil {
			t.Fatalf("raft snapshot %q must be refused", name)
		}
	}
}

func TestExtractPolicy(t *testing.T) {
	hcl := "path \"sys/policies/acl/*\" {\n  capabilities = [\"read\"]\n}\n"
	q, err := json.Marshal(hcl)
	if err != nil {
		t.Fatal(err)
	}
	cm := "data:\n  initialize.hcl: |\n    request \"p\" {\n      operation \"update\" {\n        data {\n          policy = " + string(q) + "\n        }\n      }\n    }\n"
	for name, in := range map[string]string{"configmap": cm, "hcl": hcl} {
		got, err := extractPolicy([]byte(in))
		if err != nil || got != hcl {
			t.Fatalf("extractPolicy(%s) = %q, %v", name, got, err)
		}
	}
	if _, err := extractPolicy([]byte("policy = \"no path\"")); err == nil {
		t.Fatal("a policy without a path rule must be refused")
	}
	if _, err := extractPolicy([]byte("policy = \"unterminated")); err == nil {
		t.Fatal("an unreadable policy string must be refused")
	}
}

func TestVersionAtLeast(t *testing.T) {
	want := [3]int{1, 33, 10}
	for in, ok := range map[string]bool{
		"k3s version v1.33.10+k3s1 (abc)": true,
		"k3s version v1.33.9+k3s1":        false,
		"k3s version v1.34.0+k3s1":        true,
		"k3s version v1.32.20+k3s1":       false,
		"k3s version v2.0.0":              true,
	} {
		got, v, err := versionAtLeast(in, want)
		if err != nil || got != ok || !strings.Contains(in, " "+v) || !strings.HasPrefix(v, "v") {
			t.Fatalf("versionAtLeast(%q) = %v %q %v, want %v", in, got, v, err, ok)
		}
	}
	if _, _, err := versionAtLeast("garbage", want); err == nil {
		t.Fatal("text without a version must be an error")
	}
}

func TestParseAddress(t *testing.T) {
	a, err := parseAddress(`module.seal.random_bytes.seal["r1"]`)
	if err != nil || a.Module != "module.seal" || a.Type != "random_bytes" || a.Name != "seal" || a.Key == nil || *a.Key != "r1" {
		t.Fatalf("parseAddress = %+v, %v", a, err)
	}
	a, err = parseAddress("random_password.keycloak_client_secret_salt")
	if err != nil || a.Module != "" || a.Key != nil {
		t.Fatalf("parseAddress = %+v, %v", a, err)
	}
	if _, err := parseAddress("not an address"); err == nil {
		t.Fatal("a bad address must be refused")
	}
}

const stateJSON = `{"version":4,"serial":7,"resources":[
 {"mode":"managed","type":"random_password","name":"k3s_server_token","instances":[
  {"index_key":"r1","attributes":{"result":"a","special":true}},
  {"index_key":"r2","attributes":{"result":"b","special":true}}]},
 {"mode":"data","type":"random_password","name":"k3s_server_token","instances":[{"index_key":"r1","attributes":{}}]},
 {"mode":"managed","type":"random_password","name":"keycloak_client_secret_salt","instances":[{"attributes":{"result":"s"}}]},
 {"mode":"managed","module":"module.seal","type":"random_bytes","name":"seal","instances":[{"index_key":"r1","attributes":{}}]}]}`

func TestPatchState(t *testing.T) {
	out, err := patchState([]byte(stateJSON), `random_password.k3s_server_token["r1"]`, map[string]any{"special": false, "result": "real"}, []string{"a"})
	if err != nil {
		t.Fatal(err)
	}
	var st struct {
		Serial    int `json:"serial"`
		Resources []struct {
			Instances []struct {
				Attributes map[string]any `json:"attributes"`
			} `json:"instances"`
		} `json:"resources"`
	}
	if err := json.Unmarshal(out, &st); err != nil {
		t.Fatal(err)
	}
	r1 := st.Resources[0].Instances[0].Attributes
	if st.Serial != 8 || r1["special"] != false || r1["result"] != "real" || st.Resources[0].Instances[1].Attributes["special"] != true {
		t.Fatalf("patched state = %s", out)
	}
	if _, err := patchState([]byte(stateJSON), `random_password.k3s_server_token["r1"]`, map[string]any{"special": false}, []string{"a"}); err == nil || !strings.Contains(err.Error(), "keeps the placeholder of its import in attribute result") {
		t.Fatalf("a placeholder left in the state must be refused, got %v", err)
	}
	if _, err := patchState([]byte(stateJSON), `module.seal.random_bytes.seal["r1"]`, map[string]any{"keepers": map[string]string{"generation": "1"}}, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := patchState([]byte(stateJSON), "random_password.keycloak_client_secret_salt", nil, nil); err != nil {
		t.Fatal(err)
	}
	for _, addr := range []string{`random_password.k3s_server_token["r3"]`, "random_password.k3s_server_token", `random_bytes.seal["r1"]`} {
		if _, err := patchState([]byte(stateJSON), addr, nil, nil); err == nil {
			t.Fatalf("patchState(%s) must find no resource", addr)
		}
	}
	twice := strings.Replace(stateJSON, `"index_key":"r2"`, `"index_key":"r1"`, 1)
	if _, err := patchState([]byte(twice), `random_password.k3s_server_token["r1"]`, nil, nil); err == nil {
		t.Fatal("an address found twice must be refused")
	}
	if _, err := patchState([]byte(`{"resources":[]}`), "a.b", nil, nil); err == nil {
		t.Fatal("a state without serial must be refused")
	}
}

func TestKVKeySet(t *testing.T) {
	if got := strings.Join(kvKeySet(map[string]bool{"b": true, "a/": true, "a/x": true}), ","); got != "a/,a/x,b" {
		t.Fatalf("kvKeySet = %s", got)
	}
}
