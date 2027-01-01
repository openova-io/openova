package removal

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	cloudDomain = "cloud.example.test"
	cloudRegion = "region-1"
)

// key is one access key of the stand-in cloud.
type key struct{ user, secret string }

type bucket struct {
	policy  string
	objects []string
}

func (b *bucket) grants(user string) bool {
	return strings.Contains(b.policy, "domain/domain0:user/"+user+`"`)
}

// cloud stands in for the cloud's identity and object storage services and
// for OpenBao: it answers what the two providers of the module ask, keeps what
// they make and records every deleting call. The providers reach it as the
// proxy of the cloud's own addresses, so the module runs as it is.
type cloud struct {
	mu       sync.Mutex
	serial   int
	users    map[string]string         // identifier: name
	about    map[string]map[string]any // identifier: the user as it was sent
	keys     map[string]key            // access key identifier: key
	buckets  map[string]*bucket
	bindings map[string]map[string]string
	deletes  []string
	unknown  []string
	keepKeys bool // the cloud refuses to delete an access key

	api, proxy, bao *httptest.Server
}

func word(t *testing.T) string {
	t.Helper()
	b := make([]byte, 12)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	return hex.EncodeToString(b)
}

func newCloud(t *testing.T) *cloud {
	c := &cloud{
		users: map[string]string{}, about: map[string]map[string]any{}, keys: map[string]key{},
		buckets: map[string]*bucket{}, bindings: map[string]map[string]string{},
	}
	c.api = httptest.NewTLSServer(http.HandlerFunc(c.serve))
	c.proxy = httptest.NewServer(http.HandlerFunc(c.connect))
	c.bao = httptest.NewServer(http.HandlerFunc(c.openbao))
	t.Cleanup(func() { c.proxy.Close(); c.api.Close(); c.bao.Close() })
	return c
}

// connect hands a tunnel to an address of the cloud to the stand-in, and
// refuses every other address: the test calls nothing outside.
func (c *cloud) connect(w http.ResponseWriter, r *http.Request) {
	host, _, _ := net.SplitHostPort(r.Host)
	if r.Method != http.MethodConnect || !strings.HasSuffix(host, "."+cloudDomain) {
		http.Error(w, "not an address of the stand-in cloud", http.StatusForbidden)
		return
	}
	up, err := net.Dial("tcp", c.api.Listener.Addr().String())
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	hijacker, ok := w.(http.Hijacker)
	if !ok {
		http.Error(w, "no tunnel", http.StatusInternalServerError)
		return
	}
	down, buffered, err := hijacker.Hijack()
	if err != nil {
		_ = up.Close()
		return
	}
	_, _ = io.WriteString(down, "HTTP/1.1 200 Connection established\r\n\r\n")
	go func() { _, _ = io.Copy(up, buffered); _ = up.Close() }()
	go func() { _, _ = io.Copy(down, up); _ = down.Close() }()
}

func (c *cloud) serve(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodPut && strings.HasPrefix(r.URL.RawQuery, "policy") {
		time.Sleep(time.Second) // a binding that does not wait for its grant comes first
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if strings.HasPrefix(r.Host, "iam.") {
		c.identity(w, r)
		return
	}
	c.storage(w, r)
}

func reply(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if body != nil {
		_ = json.NewEncoder(w).Encode(body)
	}
}

func (c *cloud) identity(w http.ResponseWriter, r *http.Request) {
	id := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
	what := r.Method + " " + strings.TrimSuffix(r.URL.Path, id)
	userView := func(id string) any {
		return map[string]any{"user": map[string]any{"id": id, "name": c.users[id], "description": c.about[id]["description"], "pwd_status": c.about[id]["pwd_status"], "enabled": true, "access_mode": "programmatic", "domain_id": "domain0"}}
	}
	missing := map[string]any{"error": map[string]any{"code": 404, "message": "not found"}}
	var in map[string]map[string]any
	if r.Method == http.MethodPost {
		_ = json.NewDecoder(r.Body).Decode(&in)
	}
	switch {
	case r.URL.Path == "/v3/auth/domains":
		reply(w, 200, map[string]any{"domains": []any{map[string]any{"id": "domain0", "name": "account"}}, "links": map[string]any{}})
	case r.URL.Path == "/v3/projects":
		reply(w, 200, map[string]any{"projects": []any{map[string]any{"id": "project0", "name": cloudRegion}}, "links": map[string]any{}})
	case r.Method == http.MethodPost && r.URL.Path == "/v3.0/OS-USER/users":
		c.serial++
		id := fmt.Sprintf("user%d", c.serial)
		c.users[id], _ = in["user"]["name"].(string)
		c.about[id] = in["user"]
		reply(w, 201, userView(id))
	case what == "GET /v3.0/OS-USER/users/":
		if _, ok := c.users[id]; !ok {
			reply(w, 404, missing)
			return
		}
		reply(w, 200, userView(id))
	case id == "login-protect":
		reply(w, 404, missing)
	case what == "DELETE /v3/users/":
		c.deletes = append(c.deletes, "user "+id)
		if _, ok := c.users[id]; !ok {
			reply(w, 404, missing)
			return
		}
		delete(c.users, id)
		w.WriteHeader(204)
	case r.Method == http.MethodPost && r.URL.Path == "/v3.0/OS-CREDENTIAL/credentials":
		c.serial++
		user, _ := in["credential"]["user_id"].(string)
		b := make([]byte, 20)
		_, _ = rand.Read(b)
		id := fmt.Sprintf("AK%d", c.serial)
		c.keys[id] = key{user: user, secret: hex.EncodeToString(b)}
		reply(w, 201, map[string]any{"credential": map[string]any{"access": id, "secret": c.keys[id].secret, "user_id": user, "status": "active"}})
	case what == "GET /v3.0/OS-CREDENTIAL/credentials/":
		k, ok := c.keys[id]
		if !ok {
			reply(w, 404, missing)
			return
		}
		reply(w, 200, map[string]any{"credential": map[string]any{"access": id, "user_id": k.user, "status": "active"}})
	case what == "DELETE /v3.0/OS-CREDENTIAL/credentials/":
		c.deletes = append(c.deletes, "key "+id)
		if c.keepKeys {
			reply(w, 403, map[string]any{"error": map[string]any{"code": 403, "message": "KeyHeldByTheCloud"}})
			return
		}
		if _, ok := c.keys[id]; !ok {
			reply(w, 404, missing)
			return
		}
		delete(c.keys, id)
		w.WriteHeader(204)
	default:
		c.unknown = append(c.unknown, r.Method+" "+r.Host+r.URL.Path)
		reply(w, 501, missing)
	}
}

func (c *cloud) storage(w http.ResponseWriter, r *http.Request) {
	refuse := func(status int, code string) {
		w.Header().Set("Content-Type", "application/xml")
		w.WriteHeader(status)
		if r.Method != http.MethodHead {
			_, _ = fmt.Fprintf(w, "<Error><Code>%s</Code><Message>%s</Message></Error>", code, code)
		}
	}
	name := strings.Trim(r.URL.Path, "/")
	if host, ok := strings.CutSuffix(strings.Split(r.Host, ":")[0], ".obs."+cloudRegion+"."+cloudDomain); ok {
		name = host
	}
	sub, _, _ := strings.Cut(strings.Split(r.URL.RawQuery, "&")[0], "=")
	b := c.buckets[name]
	if b == nil {
		if r.Method == http.MethodPut && sub == "" {
			c.buckets[name] = &bucket{}
			return
		}
		refuse(404, "NoSuchBucket")
		return
	}
	body, _ := io.ReadAll(r.Body)
	switch r.Method + " " + sub {
	case "HEAD ":
	case "PUT policy":
		b.policy = string(body)
	case "GET policy":
		if b.policy == "" {
			refuse(404, "NoSuchBucketPolicy")
			return
		}
		_, _ = io.WriteString(w, b.policy)
	case "DELETE policy":
		c.deletes = append(c.deletes, "policy "+name)
		b.policy = ""
		w.WriteHeader(204)
	case "DELETE ":
		c.deletes = append(c.deletes, "bucket "+name)
		if len(b.objects) > 0 {
			refuse(409, "BucketNotEmpty")
			return
		}
		delete(c.buckets, name)
		w.WriteHeader(204)
	case "GET storageClass":
		_, _ = io.WriteString(w, "<StorageClass>STANDARD</StorageClass>")
	case "GET storagePolicy":
		_, _ = io.WriteString(w, "<StoragePolicy><DefaultStorageClass>STANDARD</DefaultStorageClass></StoragePolicy>")
	case "GET versioning":
		_, _ = io.WriteString(w, "<VersioningConfiguration/>")
	case "GET logging":
		_, _ = io.WriteString(w, "<BucketLoggingStatus/>")
	case "GET quota":
		_, _ = io.WriteString(w, "<Quota><StorageQuota>0</StorageQuota></Quota>")
	case "GET storageinfo":
		_, _ = io.WriteString(w, "<GetBucketStorageInfoResult><Size>0</Size><ObjectNumber>0</ObjectNumber></GetBucketStorageInfoResult>")
	case "GET customdomain":
		_, _ = io.WriteString(w, "<ListBucketCustomDomainsResult/>")
	case "GET encryption":
		refuse(404, "NoSuchEncryptionConfiguration")
	case "GET lifecycle":
		refuse(404, "NoSuchLifecycleConfiguration")
	case "GET website":
		refuse(404, "NoSuchWebsiteConfiguration")
	case "GET cors":
		refuse(404, "NoSuchCORSConfiguration")
	case "GET tagging":
		refuse(404, "NoSuchTagSet")
	default:
		c.unknown = append(c.unknown, r.Method+" bucket ?"+sub)
		refuse(501, "NotImplemented")
	}
}

// openbao answers the login, the write and the delete of a binding.
func (c *cloud) openbao(w http.ResponseWriter, r *http.Request) {
	c.mu.Lock()
	defer c.mu.Unlock()
	path := strings.TrimPrefix(r.URL.Path, "/v1/")
	data, isData := strings.CutPrefix(path, "mounted/data/")
	meta, isMeta := strings.CutPrefix(path, "mounted/metadata/")
	switch {
	case path == "auth/kubernetes/login":
		reply(w, 200, map[string]any{"auth": map[string]any{"client_token": "stand-in", "lease_duration": 3600}})
	case path == "auth/token/lookup-self":
		reply(w, 200, map[string]any{"data": map[string]any{"id": "stand-in", "ttl": 3600}})
	case isData && r.Method != http.MethodGet && r.Method != http.MethodDelete:
		var in struct {
			Data map[string]string `json:"data"`
		}
		_ = json.NewDecoder(r.Body).Decode(&in)
		if c.bindings[data] != nil {
			reply(w, 400, map[string]any{"errors": []string{"check-and-set parameter did not match the current version"}})
			return
		}
		if b := c.buckets[in.Data["bucket"]]; b == nil || !b.grants(c.keys[in.Data["access-key-id"]].user) {
			c.unknown = append(c.unknown, "a binding whose key has no grant yet")
		}
		c.bindings[data] = in.Data
		reply(w, 200, map[string]any{"data": map[string]any{"version": 1}})
	case isMeta && r.Method == http.MethodDelete:
		c.deletes = append(c.deletes, "binding "+meta)
		delete(c.bindings, meta)
		w.WriteHeader(204)
	default:
		c.unknown = append(c.unknown, r.Method+" openbao "+path)
		reply(w, 403, map[string]any{"errors": []string{"permission denied"}})
	}
}

// taken is the deleting calls since the last look.
func (c *cloud) taken() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	d := c.deletes
	c.deletes = nil
	return d
}

// change sets something of the cloud between two runs.
func (c *cloud) change(set func()) {
	c.mu.Lock()
	defer c.mu.Unlock()
	set()
}

// put is a workload's write with an access key: the cloud's answer.
func (c *cloud) put(ak, secret, name, object string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	k, ok := c.keys[ak]
	if !ok || k.secret != secret {
		return fmt.Errorf("403 InvalidAccessKeyId")
	}
	b := c.buckets[name]
	if _, ok := c.users[k.user]; !ok || b == nil || !b.grants(k.user) {
		return fmt.Errorf("403 AccessDenied")
	}
	if !slices.Contains(b.objects, object) {
		b.objects = append(b.objects, object)
	}
	return nil
}
