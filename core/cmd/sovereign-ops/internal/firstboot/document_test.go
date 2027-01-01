package firstboot

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// theStore stands in for the object store (https) and the metadata service of
// the machine. It answers the object only to a read signed with the machine's
// keys.
type theStore struct {
	object   []byte
	noKeys   bool // the metadata service knows no role
	redirect string
	denied   int // reads refused before the role is known to the store
	// refusal is the store's error answer to every read, for its status; a
	// real one, and so this one, repeats what the request was signed with.
	refusal string
	status  int

	signature string // the signature of the last refused read
	reads     int
	asked     int // questions to the metadata service
	store     *httptest.Server
	metadata  *httptest.Server
}

func newStore(t *testing.T, object []byte) *theStore {
	t.Helper()
	s := &theStore{object: object}
	s.metadata = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.asked++
		const roles = "/latest/meta-data/iam/security-credentials/"
		switch {
		case r.URL.Path == "/latest/api/token" && r.Method == http.MethodPut && r.Header.Get("X-aws-ec2-metadata-token-ttl-seconds") != "":
			_, _ = fmt.Fprint(w, "session-1")
		case r.Header.Get("X-aws-ec2-metadata-token") != "session-1":
			w.WriteHeader(http.StatusUnauthorized)
		case s.noKeys:
			w.WriteHeader(http.StatusNotFound)
		case r.URL.Path == roles:
			_, _ = fmt.Fprint(w, "node-identity-1")
		case r.URL.Path == roles+"node-identity-1":
			_, _ = fmt.Fprint(w, `{"Code":"Success","AccessKeyId":"KEYID","SecretAccessKey":"SECRET-ROLE-KEY","Token":"SECRET-ROLE-TOKEN"}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(s.metadata.Close)
	s.store = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.reads++
		auth := r.Header.Get("Authorization")
		switch {
		case s.refusal != "":
			_, signature, _ := strings.Cut(auth, "Signature=")
			s.signature = signature
			w.WriteHeader(s.status)
			_, _ = fmt.Fprint(w, strings.NewReplacer("{signature}", signature, "{authorization}", auth, "{token}", r.Header.Get("X-Amz-Security-Token")).Replace(s.refusal))
		case !strings.HasPrefix(auth, "AWS4-HMAC-SHA256 Credential=KEYID/20261222/region-1/s3/aws4_request, SignedHeaders=host;x-amz-content-sha256;x-amz-date;x-amz-security-token, Signature="),
			r.Header.Get("X-Amz-Security-Token") != "SECRET-ROLE-TOKEN", s.reads <= s.denied:
			w.WriteHeader(http.StatusForbidden)
		case s.redirect != "":
			http.Redirect(w, r, s.redirect, http.StatusTemporaryRedirect)
		case r.URL.Path != "/control-plane/0":
			w.WriteHeader(http.StatusForbidden)
		default:
			_, _ = w.Write(s.object)
		}
	}))
	t.Cleanup(s.store.Close)
	return s
}

// documentBoot is a fake node that has only what the image carries: no staged
// file, no values. Its document hands what stageBoot stages.
func documentBoot(t *testing.T) (*boot, *fakeRunner, *bytes.Buffer, *theStore) {
	t.Helper()
	b, f, log := stageBoot(t, newLogServer(t, http.StatusOK).URL, func(v Values) {
		v["seal_files"] = []any{map[string]any{"name": "seal-1.key", "owner": "100:1000", "permissions": "0400"}}
	})
	b.chown = func(string, int, int) error { return nil }
	var files []map[string]string
	add := func(p, permissions, encoding, content string) {
		files = append(files, map[string]string{"path": p, "permissions": permissions, "encoding": encoding, "content": content})
	}
	add(etcdBackup, "0600", "", etcdFile)
	// 0400 on a node; only root may then shred it, and the test is not root.
	add(sealStaged+"/seal-1.key", "0600", "b64", base64.StdEncoding.EncodeToString([]byte("SECRET-SEAL\x00\xff")))
	entries, err := os.ReadDir(filepath.Join(b.root, stagingDir))
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		data, err := os.ReadFile(filepath.Join(b.root, stagingDir, e.Name()))
		if err != nil {
			t.Fatal(err)
		}
		add(stagingDir+"/"+e.Name(), "0600", "", string(data))
	}
	for _, p := range []string{stagingDir, etcdBackup} {
		if err := os.RemoveAll(filepath.Join(b.root, p)); err != nil {
			t.Fatal(err)
		}
	}
	doc, err := json.Marshal(map[string]any{"write_files": files, "runcmd": [][]string{{"sovereign-ops", "firstboot", "run", "--want=v1"}}})
	if err != nil {
		t.Fatal(err)
	}
	s := newStore(t, append([]byte("#cloud-config\n"), doc...))
	b.doc = s.document(t)
	return b, f, log, s
}

// document names the store's object, with the sha256 of what it holds now.
func (s *theStore) document(t *testing.T) *document {
	t.Helper()
	sum := sha256.Sum256(s.object)
	d, err := newDocument(s.store.URL+"/control-plane/0", "region-1", hex.EncodeToString(sum[:]))
	if err != nil {
		t.Fatal(err)
	}
	d.metadata, d.client, d.tries = s.metadata.URL, s.store.Client(), 3
	d.now = func() time.Time { return time.Date(2026, 12, 22, 1, 2, 3, 0, time.UTC) }
	return d
}

// TestTheWholeBootFromAnObject runs every step with nothing on the node but
// the image: the files, the seal key and the content version come from the
// object, and end where the staged form puts them.
func TestTheWholeBootFromAnObject(t *testing.T) {
	b, _, log, s := documentBoot(t)
	s.denied = 1 // the store does not know the new role at the first read
	if _, err := runBoot(context.Background(), b, ""); err != nil {
		t.Fatalf("run: %v\n%s", err, log)
	}
	for _, p := range []string{doneDir + "/complete", placedMark} {
		if !exists(b.root, p) {
			t.Errorf("%s missing", p)
		}
	}
	if data, _ := os.ReadFile(filepath.Join(b.root, etcdBackup)); string(data) != strings.Replace(etcdFile, `"etcd/region-a"`, `"etcd/region-a/cp-test"`, 1) {
		t.Errorf("etcd backup file: %q", data)
	}
	if data, _ := os.ReadFile(filepath.Join(b.root, sealDir, "seal-1.key")); string(data) != "SECRET-SEAL\x00\xff" {
		t.Errorf("seal key: %q", data)
	}
	for _, p := range []string{stagedValues, stagingDir + "/" + seedName, sealStaged + "/seal-1.key"} {
		if exists(b.root, p) {
			t.Errorf("%s left behind", p)
		}
	}
	if s.reads != 2 {
		t.Errorf("%d reads of the object, want 2", s.reads)
	}
	if strings.Contains(log.String(), "SECRET") {
		t.Errorf("a secret in the log:\n%s", log)
	}
	// A second run of a complete boot asks nobody.
	asked := s.asked
	if _, err := runBoot(context.Background(), b, ""); err != nil || s.asked != asked || s.reads != 2 {
		t.Errorf("a complete boot read the document again: %v", err)
	}
}

// TestTheDocumentsVersionIsHeldAgainstTheImages: the content version comes
// from the document's call, and a node of another version stops before k3s.
func TestTheDocumentsVersionIsHeldAgainstTheImages(t *testing.T) {
	b, f, _, _ := documentBoot(t)
	put(t, b.root, contentVersion, "v2\n")
	_, err := runBoot(context.Background(), b, "")
	if err == nil || !strings.Contains(err.Error(), "node-content mismatch: image=v2 want=v1") {
		t.Fatalf("a node of another content version: %v", err)
	}
	if n := f.count("/var/lib/catalyst/k3s-install.sh"); n != 0 {
		t.Errorf("k3s installed %d times", n)
	}
}

// TestTheObjectIsRefused: nothing is placed and no step runs, and the reason
// is named, without a key in the message or the log.
func TestTheObjectIsRefused(t *testing.T) {
	for name, c := range map[string]struct {
		change func(*testing.T, *boot, *theStore)
		want   string
		reads  int
	}{
		"another sha256": {func(_ *testing.T, _ *boot, s *theStore) { s.object = append(s.object, '\n') }, "its sha256 is ", 1},
		"no keys":        {func(_ *testing.T, _ *boot, s *theStore) { s.noKeys = true }, "the machine's identity: role: HTTP 404", 0},
		"a redirect": {func(t *testing.T, _ *boot, s *theStore) {
			other := newStore(t, s.object)
			s.redirect = other.store.URL + "/control-plane/0"
			t.Cleanup(func() {
				if other.reads != 0 {
					t.Error("the redirect was followed")
				}
			})
		}, "HTTP 307: a redirect is refused", 1},
		"not this machine's object": {func(_ *testing.T, b *boot, _ *theStore) {
			b.doc.url = strings.Replace(b.doc.url, "/control-plane/0", "/control-plane/1", 1)
		}, "HTTP 403", 3},
		"a file the program does not know": {func(t *testing.T, b *boot, s *theStore) {
			s.object = bytes.Replace(s.object, []byte(etcdBackup), []byte("/etc/cron.d/x"), 1)
			b.doc = s.document(t)
		}, `the document writes "/etc/cron.d/x", not a file of the first boot`, 1},
		"another command": {func(t *testing.T, b *boot, s *theStore) {
			s.object = bytes.Replace(s.object, []byte("sovereign-ops"), []byte("sh"), 1)
			b.doc = s.document(t)
		}, "the document's runcmd is not the one call of the first boot", 1},
	} {
		t.Run(name, func(t *testing.T) {
			b, f, log, s := documentBoot(t)
			c.change(t, b, s)
			_, err := runBoot(context.Background(), b, "")
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("error %v, want %q", err, c.want)
			}
			if s.reads != c.reads {
				t.Errorf("%d reads, want %d", s.reads, c.reads)
			}
			if strings.Contains(err.Error()+log.String(), "SECRET") {
				t.Errorf("a secret in the message or the log: %v\n%s", err, log)
			}
			for _, p := range []string{stagedValues, etcdBackup, sealStaged, placedMark} {
				if exists(b.root, p) {
					t.Errorf("%s was written", p)
				}
			}
			if !exists(b.root, failMarkDir+"/"+documentMark) || f.count("k3s-install.sh") != 0 {
				t.Error("no failure mark, or a step ran")
			}
		})
	}
}

// TestAFailedReadSaysWhy: the console is the only trace of a failed first
// boot, so each refused read logs the store's error code and message, the
// object's address and how long the program has been trying, and so does the
// last line. The answer of the store repeats the key's id, the token and the
// signature; no line does.
func TestAFailedReadSaysWhy(t *testing.T) {
	const told = `<?xml version="1.0" encoding="UTF-8"?>
<Error><Code>%s</Code><Message>%s</Message><AWSAccessKeyId>KEYID</AWSAccessKeyId>` +
		`<StringToSign>AWS4-HMAC-SHA256 {signature}</StringToSign><SignatureProvided>{signature}</SignatureProvided>` +
		`<CanonicalRequest>x-amz-security-token:{token}</CanonicalRequest></Error>`
	for name, c := range map[string]struct {
		status  int
		refusal string
		want    string
	}{
		"no right":               {403, fmt.Sprintf(told, "AccessDenied", "Access Denied"), "HTTP 403 AccessDenied: Access Denied"},
		"no object":              {404, fmt.Sprintf(told, "NoSuchKey", "The specified key does not exist."), "HTTP 404 NoSuchKey: The specified key does not exist."},
		"a wrong signature":      {403, fmt.Sprintf(told, "SignatureDoesNotMatch", "The request signature we calculated does not match.\n Check your key."), "HTTP 403 SignatureDoesNotMatch: The request signature we calculated does not match. Check your key."},
		"a wrong clock":          {403, fmt.Sprintf(told, "RequestTimeTooSkewed", "The difference between the request time and the current time is too large."), "HTTP 403 RequestTimeTooSkewed: The difference between"},
		"secrets in the message": {403, fmt.Sprintf(told, "InvalidToken", "KEYID SECRET-ROLE-KEY {token} {signature} {authorization}"), "HTTP 403 InvalidToken: [removed] [removed] [removed] [removed] "},
		"secrets in the code":    {403, fmt.Sprintf(told, "{token}", "x"), "HTTP 403, no error code in the answer"},
		"no XML":                 {503, "<html>{token} {signature}", "HTTP 503, no error code in the answer"},
		"an empty answer":        {403, " ", "HTTP 403, no error code in the answer"},
	} {
		t.Run(name, func(t *testing.T) {
			b, _, log, s := documentBoot(t)
			s.refusal, s.status = c.refusal, c.status
			clock := b.doc.now()
			b.doc.now = func() time.Time { return clock }
			b.sleep = func(_ context.Context, d time.Duration) error { clock = clock.Add(d); return nil }
			_, err := runBoot(context.Background(), b, "")
			if err == nil {
				t.Fatal("the boot went on")
			}
			var lines []string
			for _, l := range strings.Split(log.String(), "\n") {
				if strings.Contains(l, "first-boot document") {
					lines = append(lines, l)
				}
			}
			if len(lines) != 3 {
				t.Fatalf("%d lines on three tries, want one each:\n%s", len(lines), log)
			}
			for i, elapsed := range []string{"try 1 of 3, after 0s", "try 2 of 3, after 5s", "try 3 of 3, after 10s"} {
				for _, want := range []string{b.doc.url, elapsed, c.want} {
					if !strings.Contains(lines[i], want) {
						t.Errorf("line %d lacks %q: %s", i+1, want, lines[i])
					}
				}
			}
			if !strings.Contains(lines[2], "FATAL") {
				t.Errorf("the last line is not the FATAL one: %s", lines[2])
			}
			if len(s.signature) != 64 {
				t.Fatalf("the store saw the signature %q", s.signature)
			}
			for _, secret := range []string{"KEYID", "SECRET", "session-1", s.signature, "Signature="} {
				if strings.Contains(err.Error()+log.String(), secret) {
					t.Errorf("%q in the message or the log: %v\n%s", secret, err, log)
				}
			}
		})
	}
}

// TestAMissingIdentityNamesTheObject: a machine without its role never asks
// the store; its lines name the object it was to read all the same.
func TestAMissingIdentityNamesTheObject(t *testing.T) {
	b, _, log, s := documentBoot(t)
	s.noKeys = true
	if _, err := runBoot(context.Background(), b, ""); err == nil {
		t.Fatal("the boot went on")
	}
	if n := strings.Count(log.String(), "first-boot document "+b.doc.url+": try "); n != 3 {
		t.Errorf("%d lines name the object, want 3:\n%s", n, log)
	}
}

// TestASealKeyIsNeverWrittenToADisk: a seal folder that is not on memory is
// refused before the key is written.
func TestASealKeyIsNeverWrittenToADisk(t *testing.T) {
	b, _, _, _ := documentBoot(t)
	b.memoryFS = func(int) (bool, error) { return false, nil }
	if _, err := runBoot(context.Background(), b, ""); err == nil || !strings.Contains(err.Error(), "is not on a memory file system") {
		t.Fatalf("a seal folder on a disk: %v", err)
	}
	if exists(b.root, sealStaged+"/seal-1.key") {
		t.Error("the seal key was written")
	}
}

// TestTheSignatureOfThePublishedExample holds sign to the example the store's
// documentation publishes for a read of an object with a range.
func TestTheSignatureOfThePublishedExample(t *testing.T) {
	req, err := http.NewRequest(http.MethodGet, "https://examplebucket.s3.amazonaws.com/test.txt", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Range", "bytes=0-9")
	sign(req, identity{AccessKeyID: "AKIAIOSFODNN7EXAMPLE", SecretAccessKey: "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY"}, "us-east-1", time.Date(2013, 5, 24, 0, 0, 0, 0, time.UTC))
	//nolint:gosec // the key and the signature the documentation publishes as its example
	const want = "AWS4-HMAC-SHA256 Credential=AKIAIOSFODNN7EXAMPLE/20130524/us-east-1/s3/aws4_request, SignedHeaders=host;range;x-amz-content-sha256;x-amz-date, Signature=f0e8bdb87c964420e857bd35b5d6ed310bd44f0170aba48dd91039c6036bdb41"
	if got := req.Header.Get("Authorization"); got != want {
		t.Errorf("signature:\n got %s\nwant %s", got, want)
	}
}

// TestEveryFileOfTheTemplateHasItsPlace: the document is the render of the
// shared template's image form, so the program must know every path that form
// writes; a file added there and not here would stop a boot.
func TestEveryFileOfTheTemplateHasItsPlace(t *testing.T) {
	n := 0
	for p := range templateModes(t) {
		if p != etcdBackup && !strings.Contains(p, "node-firstboot") {
			continue // a file of the shell form
		}
		n++
		if p = strings.Replace(p, "${basename(f.path)}", "seal-1.key", 1); !documentPlace(p) {
			t.Errorf("%s has no place", p)
		}
	}
	if n < 7 {
		t.Errorf("%d paths of the image form read, want at least 7", n)
	}
	for _, p := range []string{stagingDir + "/x", stagingDir + "/../values.json", sealStaged + "/", sealStaged + "/a/b", sealStaged + "/..", "/etc/passwd", ""} {
		if documentPlace(p) {
			t.Errorf("%q is taken", p)
		}
	}
}

// TestTheThreeNamesOfTheObject: a call that names the object in part, beside
// --want, or by another form is refused before anything is asked.
func TestTheThreeNamesOfTheObject(t *testing.T) {
	sum := strings.Repeat("a", 64)
	for _, args := range [][]string{
		{"run"},
		{"run", "--want=v1", "--document=https://h/k", "--document-region=r", "--document-sha256=" + sum},
		{"run", "--document=https://h/k", "--document-region=r"},
		{"run", "--document=http://h/k", "--document-region=r", "--document-sha256=" + sum},
		{"run", "--document=https://h/", "--document-region=r", "--document-sha256=" + sum},
		{"run", "--document=https://h/k", "--document-region=r", "--document-sha256=" + sum[1:]},
		{"run", "--document-region=r"},
	} {
		if _, err := Main(context.Background(), append(args, "--root="+t.TempDir()), &bytes.Buffer{}); err == nil {
			t.Errorf("%v: taken", args)
		}
	}
}
