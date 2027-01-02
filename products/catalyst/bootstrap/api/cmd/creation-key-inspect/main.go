// Command creation-key-inspect lists the keys of the cloud user that a
// deployment was created with, asked with the key of its creation (FND-719).
// It runs in the engine's Pod and is given the deployment's id alone: the key
// is found here and does not leave the Pod.
//
// Usage: creation-key-inspect --provider <name>
//
// It reads {"deploymentId":"..."} on standard input and writes
// {"signedWith":"<key id>","keys":[{"keyId":"<key id>","active":true}]} on
// standard output. --provider is the cloud the caller expects; another one in
// the deployment's record is refused.
//
// No file holds a cloud key (ADR-0080). The key comes from the places the
// engine itself takes it from (providergroup.Credentials): the secret store,
// which keeps it only until the deployment is ready; the record; the variables
// file, for a cloud whose key is not one; the parent's own access. The
// parent's access may be another key by now, so the key that was found is
// compared with the print that the last run left in the work folder. Only a
// key that fits is used: the cloud is never asked with any other.
//
// The question to the cloud is put by provider-identity own-key-inspect, the
// one program for it. It gets the key through a pipe, in the same Pod. A
// program of its own does the finding because provider-identity is also
// carried by the image sovereign-ops, which has no deployments.
//
// Exit codes, the contract:
//
//	0       done
//	4 to 10 the answer of provider-identity own-key-inspect, unchanged
//	20      no place holds the key of the creation
//	21      the key that was found is not the one of the creation
//	22      the work folder does not say which key the creation used
//	23      the secret store gave no answer, and no other place has the key
//	1       every other failure
//
// On every exit but 0 standard output is empty. Standard error gets one line,
// from which both parts of the key are cut out.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"time"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/modelkeys"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providergroup"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers"
	_ "github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers/all"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/provisioner"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/store"
)

const (
	exitFailed     = 1
	exitNoKey      = 20
	exitAnotherKey = 21
	exitNoPrint    = 22
	exitNoStore    = 23
)

// bound limits the whole command: the caller's own limit ends its connection,
// not this process.
const bound = time.Minute

// asker is the program that asks the cloud. A variable for the tests.
var asker = "/usr/local/bin/provider-identity"

var reDeploymentID = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,63}$`)

// failure is an error with its exit code.
type failure struct {
	code int
	text string
}

func (f *failure) Error() string { return f.text }

func failed(code int, format string, a ...any) error {
	return &failure{code: code, text: fmt.Sprintf(format, a...)}
}

// key is the cloud's own key: the two fields its pack names, and their values.
type key struct{ idField, secretField, id, secret string }

// answer is what leaves the Pod.
type answer struct {
	SignedWith string  `json:"signedWith"`
	Keys       []owned `json:"keys"`
}

type owned struct {
	KeyID  string `json:"keyId"`
	Active bool   `json:"active"`
}

func main() {
	modelkeys.UseInstallKeys() // the secret store of the engine, whose Pod this runs in
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	code := run(ctx, os.Args[1:], os.Stdin, os.Stdout, os.Stderr)
	stop()
	os.Exit(code)
}

func run(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	ctx, cancel := context.WithTimeout(ctx, bound)
	defer cancel()
	k, got, err := inspect(ctx, args, stdin)
	if err == nil {
		if err = json.NewEncoder(stdout).Encode(got); err == nil {
			return 0
		}
	}
	line := strings.Join(strings.Fields(err.Error()), " ")
	for _, v := range []string{k.secret, k.id} {
		if v != "" {
			line = strings.ReplaceAll(line, v, "[redacted]")
		}
	}
	_, _ = fmt.Fprintln(stderr, "creation-key-inspect: "+line)
	var f *failure
	if errors.As(err, &f) {
		return f.code
	}
	return exitFailed
}

func inspect(ctx context.Context, args []string, stdin io.Reader) (key, *answer, error) {
	fs := flag.NewFlagSet("creation-key-inspect", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	provider := fs.String("provider", "", "the cloud")
	if err := fs.Parse(args); err != nil || fs.NArg() != 0 || *provider == "" {
		return key{}, nil, errors.New("usage: creation-key-inspect --provider <name>")
	}
	var in struct {
		DeploymentID string `json:"deploymentId"`
	}
	dec := json.NewDecoder(io.LimitReader(stdin, 4096))
	dec.DisallowUnknownFields()
	if dec.Decode(&in) != nil || !reDeploymentID.MatchString(in.DeploymentID) {
		return key{}, nil, errors.New(`standard input is not {"deploymentId":"..."}`)
	}
	k, err := creationKey(ctx, in.DeploymentID, *provider)
	if err != nil {
		return k, nil, err
	}
	got, err := ask(ctx, *provider, k)
	return k, got, err
}

// creationKey finds the key the deployment id was created with.
func creationKey(ctx context.Context, id, provider string) (key, error) {
	var rec store.Record
	raw, err := os.ReadFile(filepath.Join(folder("CATALYST_DEPLOYMENTS_DIR", "/var/lib/catalyst/deployments"), id+".json")) //nolint:gosec // id matches reDeploymentID
	if err != nil {
		return key{}, fmt.Errorf("the deployment's record cannot be read: %w", err)
	}
	if json.Unmarshal(raw, &rec) != nil || rec.ID != id {
		return key{}, errors.New("the deployment's record cannot be read")
	}
	req := rec.Request.ToProvisionerRequest()
	req.DeploymentID = id
	group := provisioner.ProviderGroups(&req)[0]
	if group.Provider != provider {
		return key{}, fmt.Errorf("the deployment's first cloud is %q, not %q", group.Provider, provider)
	}
	cp, err := providers.Get(provider)
	if err != nil {
		return key{}, err
	}
	profile, err := provisioner.EffectiveProfile(provider, "")
	if err != nil {
		return key{}, err
	}
	own := profile.Spec.Identity.OwnKey
	k := key{idField: own.KeyIDField, secretField: own.KeySecretField}
	if k.idField == "" || k.secretField == "" {
		return k, failed(4, "the pack %s names no key of its own", provider)
	}

	dir := providergroup.Dir(folder("CATALYST_TOFU_WORKDIR", "/var/lib/catalyst/tofu"), id, req, group)
	prints := provisioner.WorkdirPrints(dir)
	if prints[k.idField] == "" || prints[k.secretField] == "" {
		return k, failed(exitNoPrint, "the work folder does not say which key the deployment was created with")
	}

	held := req
	held.Credentials, held.CredentialsByProvider = nil, nil
	storeErr := provisioner.OpenKeptKeys(ctx, &held)
	if errors.Is(storeErr, provisioner.ErrNoKeptKeys) {
		storeErr = nil
	}
	given, err := held.CredentialsFor(provider)
	if err != nil {
		return k, err
	}
	found := providergroup.Credentials(cp, provider, given, req, dir)
	k.id, k.secret = found[k.idField], found[k.secretField]
	fits := providers.AccessPrint(k.idField, k.id) == prints[k.idField] &&
		providers.AccessPrint(k.secretField, k.secret) == prints[k.secretField]
	switch {
	case fits:
		return k, nil
	case storeErr != nil:
		return k, failed(exitNoStore, "the secret store gave no answer (%v), and no other place has the key of the creation", storeErr)
	case k.id == "" || k.secret == "":
		return k, failed(exitNoKey, "no place holds the key of the creation: looked in the secret store, which keeps it only until the deployment is ready, the record, the variables file and the parent's own access")
	}
	return k, failed(exitAnotherKey, "the key that was found is not the one of the creation: the cloud is not asked with it")
}

func folder(env, standard string) string {
	if v := strings.TrimSpace(os.Getenv(env)); v != "" {
		return v
	}
	return standard
}

// ask puts the question to the cloud with k.
func ask(ctx context.Context, provider string, k key) (*answer, error) {
	in, err := json.Marshal(map[string]any{"credentials": map[string]string{k.idField: k.id, k.secretField: k.secret}})
	if err != nil {
		return nil, err
	}
	var out, said bytes.Buffer
	cmd := exec.CommandContext(ctx, asker, "own-key-inspect", "--provider", provider) //nolint:gosec // the engine's own program, and a provider that the record named
	cmd.Stdin, cmd.Stdout, cmd.Stderr = bytes.NewReader(in), &out, &said
	cmd.WaitDelay = time.Second
	if err := cmd.Run(); err != nil {
		code := exitFailed
		var exit *exec.ExitError
		if errors.As(err, &exit) && exit.ExitCode() >= 4 && exit.ExitCode() <= 10 {
			code = exit.ExitCode()
		}
		return nil, failed(code, "%v: %s", err, said.String())
	}
	got := &answer{SignedWith: k.id}
	if json.Unmarshal(out.Bytes(), got) != nil || got.Keys == nil {
		return nil, errors.New("the answer about the keys cannot be read")
	}
	got.SignedWith = k.id
	return got, nil
}
