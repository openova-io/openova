package capools

import (
	"bytes"
	"context"
	"crypto/rand"
	_ "embed" // the policy
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/bucket"
	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/storetls"
)

// `sovereign-ops agent-snapshot-key` gives the removal of an Organization a key
// of its own for the object store of the agent platform: a user of the store
// that may list and delete in the bucket of the snapshots
// (agent-snapshot-policy.json) and do nothing else.
//
// The store knows a key only when its root key registers it, and its reader runs
// in another namespace. So the key is born once in the subtree of the birth
// ServiceAccount (the master), as the actor pools are, read back, registered in
// the store, and only then copied to the reader's subtree: a key the reader can
// mount is a key the store knows. The key never changes, and every registration
// repeats to the same state, so a run that was cut, or a store that lost its
// users, is made whole by the next run.

const (
	agentSnapshotUser   = "organization-snapshots"
	agentSnapshotRegion = "us-east-1"
	// The keys of the entry.
	keyID, keySecret = "AWS_ACCESS_KEY_ID", "AWS_SECRET_ACCESS_KEY" //nolint:gosec // G101: names, not credentials
)

// readerPath is an entry of another ServiceAccount, with its epoch: the form a
// producer role of OpenBao may write.
var readerPath = regexp.MustCompile(`^[a-z0-9-]+/sa/[a-z0-9.-]+/[a-z0-9-]+/e[1-9][0-9]*$`)

//go:embed agent-snapshot-policy.json
var agentSnapshotPolicy []byte

type snapshotKeyConfig struct {
	addr, jwtFile, birthRole, readRole, copyRole string
	master, copyPath                             string
	storeURL, rootID, rootPath                   string
}

func snapshotKeyConfigFrom(args []string, getenv func(string) string) (snapshotKeyConfig, error) {
	c := snapshotKeyConfig{
		addr:      strings.TrimRight(getenv("BAO_ADDR"), "/"),
		jwtFile:   getenv("JWT_FILE"),
		birthRole: getenv("BAO_ROLE"),
		readRole:  getenv("BAO_READ_ROLE"),
		copyRole:  getenv("BAO_COPY_ROLE"),
		master:    getenv("MASTER_PATH"),
		copyPath:  getenv("READER_PATH"),
		storeURL:  strings.TrimRight(getenv("SNAPSHOT_STORE_URL"), "/"),
		rootID:    getenv("ROOT_KEY_ID"),
		rootPath:  getenv("ROOT_KEY_PATH"),
	}
	if len(args) != 0 {
		return c, errors.New("usage: agent-snapshot-key (no argument)")
	}
	if c.addr == "" || c.jwtFile == "" || c.birthRole == "" || c.readRole == "" || c.copyRole == "" {
		return c, errors.New("BAO_ADDR, JWT_FILE, BAO_ROLE, BAO_READ_ROLE and BAO_COPY_ROLE must be set")
	}
	if !entryPath.MatchString(c.master) {
		return c, fmt.Errorf("MASTER_PATH %q: must be <namespace>/sa/<ServiceAccount>/<entry>", c.master)
	}
	if !readerPath.MatchString(c.copyPath) {
		return c, fmt.Errorf("READER_PATH %q: must be <namespace>/sa/<ServiceAccount>/<entry>/e<epoch>", c.copyPath)
	}
	if u, err := url.Parse(c.storeURL); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.Path != "" {
		return c, errors.New("SNAPSHOT_STORE_URL must be http(s)://<host>[:<port>]")
	}
	if c.rootID == "" {
		return c, errors.New("ROOT_KEY_ID, the name of the store's root key, must be set")
	}
	if !readerPath.MatchString(c.rootPath) {
		return c, fmt.Errorf("ROOT_KEY_PATH %q: must be <namespace>/sa/<ServiceAccount>/<entry>/e<epoch>", c.rootPath)
	}
	return c, nil
}

// AgentSnapshotKeyMain is the subcommand agent-snapshot-key.
func AgentSnapshotKeyMain(ctx context.Context, args []string, stderr io.Writer) ([]string, error) {
	c, err := snapshotKeyConfigFrom(args, os.Getenv)
	if err != nil {
		return nil, err
	}
	client := storetls.New(30*time.Second, os.Getenv("BAO_CACERT"))
	return untilDone(ctx, retry, stderr, func() ([]string, error) { return snapshotKeyAttempt(ctx, c, client) })
}

func snapshotKeyAttempt(ctx context.Context, c snapshotKeyConfig, client *http.Client) ([]string, error) {
	birth, err := login(ctx, client, c.addr, c.birthRole, c.jwtFile)
	if err != nil {
		return nil, err
	}
	made, err := createOnce(ctx, birth, entry{mount: "mounted", path: c.master}, func() (map[string]string, error) {
		return map[string]string{keyID: agentSnapshotUser, keySecret: rand.Text()}, nil
	})
	if err != nil {
		return nil, err
	}
	read, err := login(ctx, client, c.addr, c.readRole, c.jwtFile)
	if err != nil {
		return nil, err
	}
	key, err := read.value(ctx, "mounted", c.master)
	if err != nil {
		return nil, err
	}
	if key[keyID] == "" || key[keySecret] == "" {
		return nil, fmt.Errorf("mounted/%s holds no %s or no %s", c.master, keyID, keySecret)
	}
	// The root key's copy in this Job's own subtree, written by the secrets library.
	root, err := read.value(ctx, "mounted", c.rootPath)
	if err != nil {
		return nil, err
	}
	if root["password"] == "" {
		return nil, fmt.Errorf("mounted/%s holds no password", c.rootPath)
	}
	if err := registerSnapshotKey(ctx, c, root["password"], key[keyID], key[keySecret]); err != nil {
		return nil, err
	}
	writer, err := login(ctx, client, c.addr, c.copyRole, c.jwtFile)
	if err != nil {
		return nil, err
	}
	copied, err := createOnce(ctx, writer, entry{mount: "mounted", path: c.copyPath}, func() (map[string]string, error) {
		return map[string]string{keyID: key[keyID], keySecret: key[keySecret]}, nil
	})
	if err != nil {
		return nil, err
	}
	return []string{made, "the store knows the key " + key[keyID] + " with its one policy", copied}, nil
}

// registerSnapshotKey writes the policy, the user and the user's one policy to
// the store. Each call sets a state, so repeating them changes nothing.
func registerSnapshotKey(ctx context.Context, c snapshotKeyConfig, root, id, secret string) error {
	user, err := json.Marshal(map[string]string{"secretKey": secret, "status": "enabled"})
	if err != nil {
		return err
	}
	for _, call := range []struct {
		what, path string
		query      url.Values
		body       []byte
	}{
		{"write the policy", "add-canned-policy", url.Values{"name": {agentSnapshotUser}}, agentSnapshotPolicy},
		{"write the user", "add-user", url.Values{"accessKey": {id}}, user},
		{"give the user its policy", "set-user-or-group-policy",
			url.Values{"isGroup": {"false"}, "policyName": {agentSnapshotUser}, "userOrGroup": {id}}, nil},
	} {
		if err := c.adminCall(ctx, root, "/rustfs/admin/v3/"+call.path, call.query.Encode(), call.body); err != nil {
			return fmt.Errorf("%s in the snapshot store: %w", call.what, err)
		}
	}
	return nil
}

var errorCode = regexp.MustCompile(`<Code>([A-Za-z]+)</Code>`)

// adminCall is one signed PUT with the store's root key. The answer's code is
// all that is quoted: its message could repeat the request.
func (c snapshotKeyConfig) adminCall(ctx context.Context, root, path, query string, body []byte) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, c.storeURL+path+"?"+query, bytes.NewReader(body))
	if err != nil {
		return err
	}
	bucket.Sign(req, path, query, body, c.rootID, root, agentSnapshotRegion, time.Now())
	hc := &http.Client{Timeout: 30 * time.Second,
		// The signed request goes to the store, or nowhere.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := hc.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode == http.StatusOK {
		return nil
	}
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<14))
	code := "no code"
	if m := errorCode.FindSubmatch(b); m != nil {
		code = string(m[1])
	}
	return fmt.Errorf("the answer is status %d, %s", resp.StatusCode, code)
}
