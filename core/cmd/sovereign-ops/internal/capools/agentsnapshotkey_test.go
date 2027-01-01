package capools

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/bucket"
)

const (
	snapshotMaster = "ate-system/sa/birth/agent-snapshots"
	snapshotReader = "catalyst-system/sa/controller/agent-snapshots/e1"
	snapshotRoot   = "ate-system/sa/birth/store-key/e1"
)

// The key's rights are this list and no other: a right that is added to the
// policy, or taken from it, is added or taken here in the same change.
func TestAgentSnapshotPolicyIsThisList(t *testing.T) {
	const store, objects = "arn:aws:s3:::ate-snapshots", "arn:aws:s3:::ate-snapshots/*"
	want := map[string]any{
		"Version": "2012-10-17",
		"Statement": []any{
			map[string]any{"Effect": "Allow", "Resource": []any{store},
				"Action": []any{"s3:ListBucket", "s3:ListBucketVersions", "s3:ListBucketMultipartUploads"}},
			map[string]any{"Effect": "Allow", "Resource": []any{objects},
				"Action": []any{"s3:DeleteObject", "s3:DeleteObjectVersion", "s3:AbortMultipartUpload"}},
		},
	}
	var got map[string]any
	if err := json.Unmarshal(agentSnapshotPolicy, &got); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("the policy is\n%v\nwant\n%v", got, want)
	}
}

// keyBao answers as OpenBao does for the three roles of the Job: the birth role
// creates in its own namespace and reads no value, the read role reads its own
// subtree, the copy role creates the reader's one entry.
type keyBao struct {
	t    *testing.T
	docs map[string]map[string]string
}

func (b *keyBao) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/v1/auth/kubernetes/login" {
		var in map[string]string
		_ = json.NewDecoder(r.Body).Decode(&in)
		_, _ = fmt.Fprintf(w, `{"auth":{"client_token":%q}}`, in["role"])
		return
	}
	kind, path, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/v1/mounted/"), "/")
	doc, there := b.docs[path]
	role := r.Header.Get("X-Vault-Token")
	creates := role == "secrets-birth" && strings.HasPrefix(path, "ate-system/") || role == "producer" && path == snapshotReader
	switch {
	case creates && r.Method == http.MethodGet && kind == "metadata" && !there:
		w.WriteHeader(http.StatusNotFound)
	case creates && r.Method == http.MethodGet && kind == "metadata":
		_, _ = w.Write([]byte(`{"data":{"current_version":1,"versions":{"1":{"deletion_time":"","destroyed":false}}}}`))
	case creates && r.Method == http.MethodPost && kind == "data" && !there:
		var in struct{ Data map[string]string }
		_ = json.NewDecoder(r.Body).Decode(&in)
		b.docs[path] = in.Data
		_, _ = w.Write([]byte(`{}`))
	case role == "workload" && r.Method == http.MethodGet && kind == "data" && there && strings.HasPrefix(path, "ate-system/sa/birth/"):
		_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"data": doc}})
	default:
		b.t.Errorf("refused: %s %s %s %s", role, r.Method, kind, path)
		w.WriteHeader(http.StatusForbidden)
	}
}

// attempt runs one attempt against this OpenBao and the store at storeURL.
func (b *keyBao) attempt(storeURL string) ([]string, error) {
	b.t.Helper()
	srv := httptest.NewServer(b)
	defer srv.Close()
	jwt := filepath.Join(b.t.TempDir(), "jwt")
	if err := os.WriteFile(jwt, []byte("the-jwt"), 0o600); err != nil {
		b.t.Fatal(err)
	}
	c := snapshotKeyConfig{addr: srv.URL, jwtFile: jwt, birthRole: "secrets-birth", readRole: "workload", copyRole: "producer",
		master: snapshotMaster, copyPath: snapshotReader, storeURL: storeURL, rootID: "root-id", rootPath: snapshotRoot}
	return snapshotKeyAttempt(context.Background(), c, srv.Client())
}

// The reader's copy appears only after the store took the key, a cut run is
// finished with the same key, and no value is printed.
func TestAgentSnapshotKeyIsCopiedOnlyWhenTheStoreKnowsIt(t *testing.T) {
	refuse := "set-user-or-group-policy"
	var calls []string
	var secret string
	store := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		name := strings.TrimPrefix(r.URL.Path, "/rustfs/admin/v3/")
		if r.Method != http.MethodPut || !strings.Contains(r.Header.Get("Authorization"), "Credential=root-id/") {
			t.Errorf("%s %s is not a write with the root key", r.Method, r.URL.Path)
		}
		body, _ := io.ReadAll(r.Body)
		if name == "add-user" {
			var in map[string]string
			_ = json.Unmarshal(body, &in)
			if secret != "" && secret != in["secretKey"] {
				t.Error("the second run registers another secret")
			}
			secret = in["secretKey"]
		}
		calls = append(calls, name+"?"+r.URL.RawQuery)
		if name == refuse {
			w.WriteHeader(http.StatusForbidden)
			_, _ = fmt.Fprintf(w, "<Error><Code>AccessDenied</Code><Message>%s</Message></Error>", secret)
		}
	}))
	defer store.Close()

	b := &keyBao{t: t, docs: map[string]map[string]string{snapshotRoot: {"password": "root-secret-of-the-test"}}}
	_, err := b.attempt(store.URL)
	if err == nil || !strings.Contains(err.Error(), "status 403, AccessDenied") || strings.Contains(err.Error(), secret) {
		t.Fatalf("a refused registration = %v; want the status and the code, and no value", err)
	}
	if _, there := b.docs[snapshotReader]; there {
		t.Fatal("the reader has a key that the store does not know")
	}

	refuse, calls = "", nil
	evidence, err := b.attempt(store.URL)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"add-canned-policy?name=organization-snapshots", "add-user?accessKey=organization-snapshots",
		"set-user-or-group-policy?isGroup=false&policyName=organization-snapshots&userOrGroup=organization-snapshots"}; !slices.Equal(calls, want) {
		t.Errorf("calls = %v, want %v", calls, want)
	}
	if got := b.docs[snapshotReader]; len(b.docs) != 3 || !maps.Equal(got, b.docs[snapshotMaster]) || got[keySecret] != secret || len(secret) < 26 {
		t.Error("the reader's entry is not the registered key")
	}
	if strings.Contains(strings.Join(evidence, "\n"), secret) {
		t.Error("the secret is in the output")
	}
	if _, err := b.attempt(store.URL); err != nil { // a store that lost its users gets them again
		t.Error(err)
	}
}

func TestAgentSnapshotKeyConfig(t *testing.T) {
	good := map[string]string{"BAO_ADDR": "https://bao", "JWT_FILE": "/jwt", "BAO_ROLE": "a", "BAO_READ_ROLE": "b", "BAO_COPY_ROLE": "c",
		"MASTER_PATH": snapshotMaster, "READER_PATH": snapshotReader, "SNAPSHOT_STORE_URL": "http://store:9000",
		"ROOT_KEY_ID": "id", "ROOT_KEY_PATH": snapshotRoot}
	from := func(m map[string]string) error {
		_, err := snapshotKeyConfigFrom(nil, func(k string) string { return m[k] })
		return err
	}
	if err := from(good); err != nil {
		t.Fatal(err)
	}
	if _, err := snapshotKeyConfigFrom([]string{"x"}, func(k string) string { return good[k] }); err == nil {
		t.Error("an argument is taken")
	}
	for k := range good {
		bad := maps.Clone(good)
		delete(bad, k)
		if from(bad) == nil {
			t.Errorf("without %s the configuration is taken", k)
		}
	}
	for k, v := range map[string]string{"READER_PATH": snapshotMaster, "ROOT_KEY_PATH": snapshotMaster, "MASTER_PATH": "ate-system/sa/../x/y", "SNAPSHOT_STORE_URL": "store:9000"} {
		bad := maps.Clone(good)
		bad[k] = v
		if from(bad) == nil {
			t.Errorf("%s=%s is taken", k, v)
		}
	}
}

// s3 is one signed request to a real store.
func s3(t *testing.T, base, id, secret, method, path, query, body string) (int, string) {
	t.Helper()
	req, err := http.NewRequest(method, base+path+"?"+query, bytes.NewReader([]byte(body)))
	if err != nil {
		t.Fatal(err)
	}
	bucket.Sign(req, path, query, []byte(body), id, secret, agentSnapshotRegion, time.Now())
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

// TestAgentSnapshotKeyOnARealStore runs the store's own program (RUSTFS_BIN, the
// version the platform installs) and tries the key on it: it lists and deletes
// in the snapshots' bucket, and is refused everything else.
func TestAgentSnapshotKeyOnARealStore(t *testing.T) {
	bin := os.Getenv("RUSTFS_BIN")
	if bin == "" {
		t.Skip("RUSTFS_BIN names no rustfs program")
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	_ = l.Close()
	base := "http://" + addr
	var log bytes.Buffer
	cmd := exec.Command(bin, "server", "--address", addr, t.TempDir()) //nolint:gosec // G204: the program the test was given
	cmd.Env = append(os.Environ(), "RUSTFS_ACCESS_KEY=root-id", "RUSTFS_SECRET_KEY=root-secret-of-the-test", "RUSTFS_CONSOLE_ENABLE=false")
	cmd.Stdout, cmd.Stderr = &log, &log
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		if t.Failed() {
			t.Log(log.String())
		}
	})
	root := func(method, path, query, body string) (int, string) {
		return s3(t, base, "root-id", "root-secret-of-the-test", method, path, query, body)
	}
	for end := time.Now().Add(time.Minute); ; time.Sleep(200 * time.Millisecond) {
		if c, err := net.Dial("tcp", addr); err == nil {
			_ = c.Close()
			if code, _ := root(http.MethodGet, "/", "", ""); code == http.StatusOK {
				break
			}
		}
		if time.Now().After(end) {
			t.Fatal("the store does not answer")
		}
	}
	must := func(method, path, query, body string) string {
		t.Helper()
		code, out := root(method, path, query, body)
		if code/100 != 2 {
			t.Fatalf("root %s %s?%s = %d %s", method, path, query, code, out)
		}
		return out
	}
	for _, b := range []string{"/ate-snapshots", "/other"} {
		must(http.MethodPut, b, "", "")
		must(http.MethodPut, b+"/kagent/atespaces/acme/one", "", "disk")
		must(http.MethodPut, b+"/kagent/atespaces/acme/two", "", "disk")
	}
	upload := regexp.MustCompile(`<UploadId>([^<]+)</UploadId>`)
	begun := upload.FindStringSubmatch(must(http.MethodPost, "/ate-snapshots/kagent/atespaces/acme/three", "uploads=", ""))
	if begun == nil {
		t.Fatal("no upload was begun")
	}

	b := &keyBao{t: t, docs: map[string]map[string]string{snapshotRoot: {"password": "root-secret-of-the-test"}}}
	for range 2 { // the second run changes nothing and passes too
		if _, err := b.attempt(base); err != nil {
			t.Fatal(err)
		}
	}
	key := b.docs[snapshotReader]
	const one, two = "/kagent/atespaces/acme/one", "/kagent/atespaces/acme/two"
	batch := "<Delete><Object><Key>" + two[1:] + "</Key></Object></Delete>"
	for _, c := range []struct {
		method, path, query, body string
		allowed                   bool
	}{
		{http.MethodGet, "/ate-snapshots" + one, "", "", false},
		{http.MethodHead, "/ate-snapshots" + one, "", "", false},
		{http.MethodPut, "/ate-snapshots/kagent/atespaces/acme/new", "", "x", false},
		{http.MethodPost, "/ate-snapshots/kagent/atespaces/acme/new", "uploads=", "", false},
		{http.MethodPut, "/ate-snapshots", "versioning=", "<VersioningConfiguration><Status>Enabled</Status></VersioningConfiguration>", false},
		{http.MethodGet, "/ate-snapshots", "policy=", "", false},
		{http.MethodDelete, "/ate-snapshots", "", "", false},
		{http.MethodPut, "/another", "", "", false},
		{http.MethodGet, "/other", "list-type=2", "", false},
		{http.MethodGet, "/other", "uploads=", "", false},
		{http.MethodGet, "/other", "versions=", "", false},
		{http.MethodGet, "/other" + one, "", "", false},
		{http.MethodDelete, "/other" + one, "", "", false},
		{http.MethodGet, "/rustfs/admin/v3/list-users", "", "", false},
		{http.MethodPut, "/rustfs/admin/v3/add-user", "accessKey=another", `{"secretKey":"another-secret","status":"enabled"}`, false},
		{http.MethodPut, "/rustfs/admin/v3/set-user-or-group-policy", url.Values{"isGroup": {"false"}, "policyName": {"readwrite"}, "userOrGroup": {agentSnapshotUser}}.Encode(), "", false},
		{http.MethodGet, "/ate-snapshots", "list-type=2&prefix=kagent%2Fatespaces%2Facme%2F", "", true},
		{http.MethodGet, "/ate-snapshots", "prefix=kagent%2Fatespaces%2Facme%2F&versions=", "", true},
		{http.MethodGet, "/ate-snapshots", "prefix=kagent%2Fatespaces%2Facme%2F&uploads=", "", true},
		{http.MethodDelete, "/ate-snapshots" + one, "", "", true},
		{http.MethodPost, "/ate-snapshots", "delete=", batch, true},
		{http.MethodDelete, "/ate-snapshots/kagent/atespaces/acme/three", "uploadId=" + url.QueryEscape(begun[1]), "", true},
	} {
		code, out := s3(t, base, key[keyID], key[keySecret], c.method, c.path, c.query, c.body)
		if c.allowed && code/100 != 2 || !c.allowed && code != http.StatusForbidden {
			t.Errorf("%s %s?%s = %d %s; allowed must be %v", c.method, c.path, c.query, code, out, c.allowed)
		}
	}
	// A deletion in several objects answers 200 whatever happened to each.
	code, _ := s3(t, base, key[keyID], key[keySecret], http.MethodPost, "/other", "delete=", batch)
	left := must(http.MethodGet, "/other", "list-type=2", "")
	if !strings.Contains(left, one[1:]) || !strings.Contains(left, two[1:]) {
		t.Errorf("the other bucket lost an object (the answer was %d): %s", code, left)
	}
	if left := must(http.MethodGet, "/ate-snapshots", "list-type=2", ""); strings.Contains(left, "<Key>") {
		t.Errorf("the snapshots are still there: %s", left)
	}
	if left := must(http.MethodGet, "/ate-snapshots", "uploads=", ""); strings.Contains(left, "<UploadId>") {
		t.Errorf("the unfinished upload is still there: %s", left)
	}
}
