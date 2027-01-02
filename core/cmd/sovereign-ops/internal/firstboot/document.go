package firstboot

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"

	"sigs.k8s.io/yaml"
)

// document is the source of the first boot on a cloud that may store no
// value of the installation in user data. The user data then names only an
// object (its https address, the store's region and the sha256 of its bytes),
// and the object holds the cloud-config the other clouds put in user data:
// the files of the staging folders and the one call of this program. The
// program reads the object with the machine's own identity (short-lived keys
// from the metadata service, session tokens required; the read is signed),
// checks the sha256, places the files where cloud-init would have written
// them, takes the content version from the document's call, and goes on
// exactly as it does with user data. The document is never written whole to
// the disk. The machine's console is the only trace of a failed read, so each
// one is logged with the object's address, the time spent and the store's
// error code and message, and with nothing else of the answer: the store's
// error answer repeats the key's id, the token and the signature.
type document struct {
	url, region, sum string

	metadata string // the address of the metadata service
	client   *http.Client
	now      func() time.Time
	tries    int
	wait     time.Duration
}

const (
	metadataService = "http://169.254.169.254"
	// documentLimit bounds the object: the largest document measured is
	// under 32 KiB.
	documentLimit = 1 << 20
	documentMark  = "first-boot-document-FAILED"
	// etcdBackup is the one file of the document that has no staged place:
	// user data writes it straight to the k3s folder.
	etcdBackup = "/etc/rancher/k3s/config.yaml.d/etcd-s3.yaml"
)

var (
	codeForm   = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9.]{0,63}$`)
	sumForm    = regexp.MustCompile(`^[0-9a-f]{64}$`)
	regionForm = regexp.MustCompile(`^[a-z0-9-]{1,64}$`)
)

// errFinal marks an answer that another try cannot change.
var errFinal = errors.New("not tried again")

// newDocument checks the three values user data names the object by. A new
// machine's identity can take minutes to be known to the store, so the read
// is tried for ten minutes.
func newDocument(address, region, sum string) (*document, error) {
	u, err := url.Parse(address)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || strings.Trim(u.Path, "/") == "" {
		return nil, errors.New("the document's address is not the https address of one object")
	}
	if !regionForm.MatchString(region) {
		return nil, errors.New("the document's region is not a region code")
	}
	if !sumForm.MatchString(sum) {
		return nil, errors.New("the document's sha256 is not 64 hexadecimal digits")
	}
	c := pushClient()
	c.Timeout = time.Minute
	return &document{url: address, region: region, sum: sum, metadata: metadataService, client: c, now: time.Now, tries: 120, wait: 5 * time.Second}, nil
}

// get reads one address and returns its body on 200; the body of another
// answer is given to why, whose text the error carries. A redirect is refused:
// the signed read goes to the address user data names, or nowhere.
func (d *document) get(req *http.Request, limit int64, why func([]byte) string) ([]byte, error) {
	c := *d.client
	c.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := c.Do(req) // #nosec G704 -- the metadata service and the object user data names
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	switch {
	case resp.StatusCode/100 == 3:
		return nil, fmt.Errorf("HTTP %d: a redirect is refused: %w", resp.StatusCode, errFinal)
	case resp.StatusCode != http.StatusOK && why == nil:
		return nil, fmt.Errorf("HTTP %d", resp.StatusCode)
	case resp.StatusCode != http.StatusOK:
		// A body cut short or unreadable has no code to name: the status stands.
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<16))
		return nil, fmt.Errorf("HTTP %d%s", resp.StatusCode, why(body))
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(body)) > limit {
		return nil, fmt.Errorf("larger than %d bytes: %w", limit, errFinal)
	}
	return body, nil
}

// identity is the short-lived keys of the machine's own role.
type identity struct {
	Code            string
	AccessKeyID     string `json:"AccessKeyId"`
	SecretAccessKey string
	Token           string
}

// machineIdentity reads the keys from the metadata service, with a session
// token (the machines refuse a read without one).
func (d *document) machineIdentity(ctx context.Context) (identity, error) {
	var id identity
	ask := func(method, p string, h map[string]string) ([]byte, error) {
		req, err := http.NewRequestWithContext(ctx, method, d.metadata+p, nil)
		if err != nil {
			return nil, err
		}
		for k, v := range h {
			req.Header.Set(k, v)
		}
		return d.get(req, 1<<16, nil)
	}
	session, err := ask(http.MethodPut, "/latest/api/token", map[string]string{"X-aws-ec2-metadata-token-ttl-seconds": "300"})
	if err != nil {
		return id, fmt.Errorf("session token: %w", err)
	}
	h := map[string]string{"X-aws-ec2-metadata-token": strings.TrimSpace(string(session))}
	const roles = "/latest/meta-data/iam/security-credentials/"
	names, err := ask(http.MethodGet, roles, h)
	if err != nil {
		return id, fmt.Errorf("role: %w", err)
	}
	name, _, _ := strings.Cut(strings.TrimSpace(string(names)), "\n")
	if name == "" {
		return id, errors.New("the machine has no role")
	}
	data, err := ask(http.MethodGet, roles+url.PathEscape(name), h)
	if err != nil {
		return id, fmt.Errorf("keys: %w", err)
	}
	if json.Unmarshal(data, &id) != nil || id.Code != "Success" || id.AccessKeyID == "" || id.SecretAccessKey == "" || id.Token == "" {
		return identity{}, errors.New("the answer holds no keys")
	}
	return id, nil
}

// sign adds the signature (version 4) of a read of the object store to req:
// every header set on req, the host and the time are signed, the body is
// empty.
func sign(req *http.Request, id identity, region string, now time.Time) {
	hash := func(b []byte) string { s := sha256.Sum256(b); return hex.EncodeToString(s[:]) }
	mac := func(key []byte, s string) []byte {
		m := hmac.New(sha256.New, key)
		_, _ = m.Write([]byte(s))
		return m.Sum(nil)
	}
	stamp := now.UTC().Format("20060102T150405Z")
	empty := hash(nil)
	req.Header.Set("X-Amz-Date", stamp)
	req.Header.Set("X-Amz-Content-Sha256", empty)
	if id.Token != "" {
		req.Header.Set("X-Amz-Security-Token", id.Token)
	}
	names := []string{"host"}
	for k := range req.Header {
		names = append(names, strings.ToLower(k))
	}
	sort.Strings(names)
	var canonical strings.Builder
	for _, n := range names {
		v := req.Header.Get(n)
		if n == "host" {
			v = req.URL.Host
		}
		canonical.WriteString(n + ":" + strings.TrimSpace(v) + "\n")
	}
	signed := strings.Join(names, ";")
	request := strings.Join([]string{req.Method, req.URL.EscapedPath(), "", canonical.String(), signed, empty}, "\n")
	scope := strings.Join([]string{stamp[:8], region, "s3", "aws4_request"}, "/")
	key := []byte("AWS4" + id.SecretAccessKey)
	for _, part := range strings.Split(scope, "/") {
		key = mac(key, part)
	}
	signature := mac(key, strings.Join([]string{"AWS4-HMAC-SHA256", stamp, scope, hash([]byte(request))}, "\n"))
	req.Header.Set("Authorization", "AWS4-HMAC-SHA256 Credential="+id.AccessKeyID+"/"+scope+", SignedHeaders="+signed+", Signature="+hex.EncodeToString(signature))
}

// storeError is the code and the message of the store's error answer, and
// nothing else of it. Every value of secrets is taken out of the message, which
// is the store's text, and it is one printable line of at most 300 characters.
func storeError(body []byte, secrets ...string) string {
	var e struct {
		XMLName xml.Name `xml:"Error"`
		Code    string
		Message string
	}
	code := ""
	if xml.Unmarshal(body, &e) == nil {
		code = strings.TrimSpace(e.Code)
	}
	if !codeForm.MatchString(code) || slices.Contains(secrets, code) {
		return ", no error code in the answer"
	}
	message := e.Message
	for _, s := range secrets {
		if s != "" {
			message = strings.ReplaceAll(message, s, "[removed]")
		}
	}
	message = strings.Map(func(r rune) rune {
		if unicode.IsPrint(r) {
			return r
		}
		return ' '
	}, message)
	line := []rune(strings.Join(strings.Fields(message), " "))
	return " " + code + ": " + string(line[:min(len(line), 300)])
}

// once reads the object once and checks its sha256.
func (d *document) once(ctx context.Context) ([]byte, error) {
	id, err := d.machineIdentity(ctx)
	if err != nil {
		return nil, fmt.Errorf("the machine's identity: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, d.url, nil)
	if err != nil {
		return nil, err
	}
	sign(req, id, d.region, d.now())
	authorization := req.Header.Get("Authorization")
	_, signature, _ := strings.Cut(authorization, "Signature=")
	body, err := d.get(req, documentLimit, func(answer []byte) string {
		return storeError(answer, authorization, signature, id.Token, id.SecretAccessKey, id.AccessKeyID)
	})
	if err != nil {
		return nil, fmt.Errorf("the read: %w", err)
	}
	if got := sha256.Sum256(body); hex.EncodeToString(got[:]) != d.sum {
		return nil, fmt.Errorf("its sha256 is %s, user data names %s: %w", hex.EncodeToString(got[:]), d.sum, errFinal)
	}
	return body, nil
}

// placeDocument reads the document and places its files, and returns the
// content version its call names. A run after the staged files were placed
// only reads the version: the files are at their final paths.
func (b *boot) placeDocument(ctx context.Context) (string, error) {
	body, err := b.documentBytes(ctx)
	if err != nil {
		return "", err
	}
	b.docSum = shaOf(body)
	files, want, err := parseDocument(body)
	if err != nil {
		return "", err
	}
	if b.stagedForm() {
		return want, nil
	}
	for _, f := range files {
		if err := b.placeDocumentFile(f); err != nil {
			return "", err
		}
	}
	b.logf("first-boot document: %d files placed", len(files))
	return want, nil
}

// documentSum is the sha256 of what this machine boots from: the document the
// call named, else the values file user data wrote. It tells two documents
// apart and says nothing of what they hold.
func (b *boot) documentSum(d *stageDir) string {
	if b.docSum != "" {
		return b.docSum
	}
	var data []byte
	err := fs.ErrNotExist
	if d != nil {
		data, err = d.read("values.json")
	}
	if err != nil {
		data, err = os.ReadFile(b.values) // #nosec G304 -- the values file the run has just read
	}
	if err != nil {
		return "unknown"
	}
	return shaOf(data)
}

func shaOf(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// readDocument reads the document from file, or from in when file is "-": a
// document handed over a connection never lies whole on the machine's disk and
// never stands on a command line.
func readDocument(file string, in io.Reader) ([]byte, error) {
	if file != "-" {
		f, err := os.Open(file) // #nosec G304 -- the file the caller names, as root
		if err != nil {
			return nil, err
		}
		defer func() { _ = f.Close() }()
		in = f
	}
	body, err := io.ReadAll(io.LimitReader(in, documentLimit+1))
	if err != nil {
		return nil, fmt.Errorf("the first boot's document: %w", err)
	}
	if len(body) > documentLimit {
		return nil, fmt.Errorf("the first boot's document is larger than %d bytes", documentLimit)
	}
	return body, nil
}

// documentBytes reads the document from the one source the call named. A read
// of an object is tried again; a file or the standard input is read once.
func (b *boot) documentBytes(ctx context.Context) ([]byte, error) {
	if b.docBody != nil {
		return b.docBody()
	}
	start := b.doc.now()
	for i := 1; ; i++ {
		body, err := b.doc.once(ctx)
		if err == nil {
			return body, nil
		}
		err = fmt.Errorf("first-boot document %s: try %d of %d, after %s: %w", b.doc.url, i, b.doc.tries, b.doc.now().Sub(start).Round(time.Second), err)
		if i >= b.doc.tries || errors.Is(err, errFinal) {
			return nil, err
		}
		b.logf("%v", err)
		if serr := b.sleep(ctx, b.doc.wait); serr != nil {
			return nil, serr
		}
	}
}

// documentFile is one file of the document.
type documentFile struct {
	path string
	mode os.FileMode
	data []byte
}

// parseDocument reads the cloud-config: the files, each at a place the
// program knows, and one call of this program. Anything else is refused by
// name: nothing but this program acts on the document, so an entry it does
// not know would otherwise be lost in silence.
func parseDocument(body []byte) ([]documentFile, string, error) {
	var doc struct {
		WriteFiles []struct {
			Path        string `json:"path"`
			Permissions string `json:"permissions"`
			Encoding    string `json:"encoding"`
			Content     string `json:"content"`
		} `json:"write_files"`
		RunCmd [][]string `json:"runcmd"`
	}
	if err := yaml.UnmarshalStrict(body, &doc); err != nil {
		// The parser's message can quote the document, which holds secrets.
		return nil, "", errors.New("the document is not a cloud-config of write_files and one runcmd call")
	}
	call := []string{"sovereign-ops", "firstboot", "run"}
	want := ""
	if len(doc.RunCmd) == 1 && len(doc.RunCmd[0]) == len(call)+1 && slices.Equal(doc.RunCmd[0][:len(call)], call) {
		want, _ = strings.CutPrefix(doc.RunCmd[0][len(call)], "--want=")
	}
	if want == "" || strings.HasPrefix(want, "-") {
		return nil, "", errors.New("the document's runcmd is not the one call of the first boot with its content version")
	}
	files := make([]documentFile, 0, len(doc.WriteFiles))
	seen := map[string]bool{}
	for _, e := range doc.WriteFiles {
		if !documentPlace(e.Path) {
			return nil, "", fmt.Errorf("the document writes %q, not a file of the first boot", e.Path)
		}
		if seen[e.Path] {
			return nil, "", fmt.Errorf("the document writes %s twice", e.Path)
		}
		seen[e.Path] = true
		f := documentFile{path: e.Path, mode: 0o644, data: []byte(e.Content)}
		if e.Permissions != "" {
			m, err := strconv.ParseUint(e.Permissions, 8, 32)
			if err != nil || !permForm.MatchString(e.Permissions) {
				return nil, "", fmt.Errorf("the document's %s: permissions %q are not three octal digits", e.Path, e.Permissions)
			}
			f.mode = os.FileMode(m)
		}
		switch e.Encoding {
		case "":
		case "b64":
			data, err := base64.StdEncoding.DecodeString(string(bytes.TrimSpace(f.data)))
			if err != nil {
				return nil, "", fmt.Errorf("the document's %s: not base64", e.Path)
			}
			f.data = data
		default:
			return nil, "", fmt.Errorf("the document's %s: encoding %q is not known", e.Path, e.Encoding)
		}
		files = append(files, f)
	}
	return files, want, nil
}

// documentPlace tells whether p is a file user data hands the program.
func documentPlace(p string) bool {
	if p == etcdBackup {
		return true
	}
	_, _, ok := stagedPlace(p)
	return ok && path.Clean(p) == p
}

func (b *boot) placeDocumentFile(f documentFile) error {
	dir, name, staged := stagedPlace(f.path)
	if !staged {
		return writeFile(b.path(f.path), f.data, f.mode)
	}
	d, err := b.makeStage(dir)
	if err != nil {
		return err
	}
	defer d.close()
	return d.write(name, f.data, f.mode)
}
