// Command provider-identity mints, rotates, revokes and probes the cloud
// identity of one Sovereign, works on the keys of the identity a supplied key
// belongs to, and closes and reads the network access the creation opened for
// the parent, through the adapter of its provider pack.
//
// Usage: provider-identity <mint|rotate|revoke|probe|own-key-address|own-key-inspect|own-key-answer|own-key-route|own-key-make|own-key-disable|own-key-enable|own-key-delete|storage-key-inspect|storage-key-disable|storage-key-delete|parent-access-close|parent-access-read> --provider <name> [--call <kind>] [--candidate] [--pack <folder>]
//
// It reads one JSON object on standard input and writes one on standard
// output. A credential comes in and goes out only there: never in an
// argument, an environment variable, a file or a log line. Standard error
// carries one line on a failure, from which every credential value of the
// input and of the answer is cut out.
//
//	verb    input                                                        output on exit 0
//	mint    {"credentials":{...},"deploymentId":"...","sovereignFqdn":"...","requestId":"..."}   {"identity":"...","keyId":"...","credentials":{...}}
//	rotate  the same, signed with a key of the identity                   the same, a second key of the identity
//	revoke  {"credentials":{...},"keyId":"..."}                          {}
//	probe   {"credentials":{...}}                                        {"accepted":true}
//
//	own-key-address  {"credentials":{...}}                 {"address":"https://..."}
//	own-key-inspect  {"credentials":{...}}                 {"user":"...","keys":[{"keyId":"...","active":true,"createdAt":"...","lastUsedAt":"...","lastUsedUnread":"...","noUse":true}]}
//	own-key-answer   {"credentials":{...}}                 {"accepted":false,"answer":"<status> <error code>"}
//	own-key-route    {"credentials":{...}}                 {"published":true,"answer":"<status> <error code>"}
//	own-key-make     {"credentials":{...}}                 {"identity":"...","keyId":"...","credentials":{...}}
//	own-key-disable  {"credentials":{...},"keyId":"..."}   {}; own-key-enable and own-key-delete are alike
//
//	parent-access-close  {"credentials":{...},"deploymentId":"...","sovereignFqdn":"...",
//	                      "regions":[{"code":"...","cloudRegion":"..."}],"sources":["<IPv4 range>"]}   {}
//	parent-access-read   the same                                                         {"open":["..."]}
//
// parent-access-close removes the rules that let the sources reach the
// Kubernetes API port. That they are gone is said by parent-access-read alone:
// an empty list is the cloud's answer that nothing is open.
//
// lastUsedAt is there only when the cloud answered a time; without it
// lastUsedUnread says why. noUse is there only when the cloud was read and
// answered that it knows no use of the key.
//
// own-key-address tells, without a call to the cloud, at which address of an
// identity service the own-key verbs work; the record of a measurement names it.
//
// own-key-answer tells what the cloud answers to a call signed with the key and
// judges nothing. The call is the one of probe; --call takes one of the kinds
// that a Sovereign's key is used for instead: identity (the call of probe),
// machines or storage, each read-only. own-key-route asks, on a pack without own-key verbs, whether
// the cloud's identity address publishes them. With --candidate the own-key
// verbs run on the calls that such a pack has from the vendor's documentation;
// only the measurement of a cloud (sovereign-ops measure-cloud-key) uses that.
//
// The storage-key verbs read, switch off and end the separate key of the pack's
// object store. --pack names the folder of the pack, whose profile.yaml says
// which key that is and what was measured of the cloud. storage_key.go has their
// input and output.
//
// Exit codes, the contract:
//
//	0  done (probe: the cloud accepts the credentials)
//	3  probe only: the cloud answered that it does not accept them
//	4  the pack cannot do the verb (mint, rotate and revoke on a pack that
//	   cannot mint identities, the own-key verbs on one that has none, the
//	   storage-key verbs on one whose object store has no such key, the
//	   parent-access verbs on one that has no such call)
//	5  own-key verbs: the identity lacks the right for the call
//	6  own-key-make: the identity holds as many keys as the cloud allows
//	7  own-key verbs: the caller is no user with keys of its own
//	8  own-key verbs: the cloud does not accept the key that signs the call
//	9  own-key-disable, -enable, -delete: the identity holds no such key
//	10 own-key verbs: any other answer of the cloud that it changed nothing
//	11 storage-key verbs: refused by the platform's own rules
//	1  every other failure: wrong usage, an input refused, a pack that is
//	   not known, the cloud refused the call or did not answer; for probe,
//	   the state of the key is not known and is neither live nor dead; for
//	   the parent-access verbs, what is open is not known; for
//	   own-key-make, a key may have been made, and the call is not repeated;
//	   for the other own-key verbs, the state is read with own-key-inspect
//
// Exit codes 5 to 11 say that the call changed nothing. The storage-key verbs
// answer with 5, 7, 8 and 10 as the own-key verbs do.
//
// On every exit but 0 and 3 standard output is empty: no part of a key is
// printed. mint and rotate are idempotent by requestId: a repeat of the same
// request after a failure replaces the key that request made and never makes
// a third one.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/signal"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers"
	_ "github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers/all"
)

// Exit codes.
const (
	exitDone        = 0
	exitFailed      = 1
	exitRejected    = 3
	exitUnsupported = 4
)

// ownKeyExit is the exit code of each answer of the cloud to an own-key verb.
var ownKeyExit = map[providers.OwnKeyErrorKind]int{
	providers.OwnKeyRightMissing: 5,
	providers.OwnKeyLimitReached: 6,
	providers.OwnKeyUnsuitable:   7,
	providers.OwnKeyRefused:      8,
	providers.OwnKeyGone:         9,
	providers.OwnKeyNothingDone:  10,
}

// callLimit bounds one call of the adapter.
const callLimit = 2 * time.Minute

// maxInput bounds standard input.
const maxInput = 1 << 20

// redacted replaces a credential value in a line of standard error.
const redacted = "[redacted]"

const usage = "usage: provider-identity <mint|rotate|revoke|probe|own-key-address|own-key-inspect|own-key-answer|own-key-route|own-key-make|own-key-disable|own-key-enable|own-key-delete|storage-key-inspect|storage-key-disable|storage-key-delete|parent-access-close|parent-access-read> --provider <name> [--call <identity|machines|storage>, own-key-answer only] [--candidate] [--pack <folder>]"

// request is the input of every verb. fields names which keys each verb
// takes; a key a verb does not take is refused.
type request struct {
	Credentials   map[string]string `json:"credentials"`
	DeploymentID  string            `json:"deploymentId"`
	SovereignFQDN string            `json:"sovereignFqdn"`
	KeyID         string            `json:"keyId"`
	RequestID     string            `json:"requestId"`

	Regions []providers.ParentAccessRegion `json:"regions"`
	Sources []string                       `json:"sources"`
}

// fields are the input keys of each verb besides credentials, all required.
var fields = map[string][]string{
	"mint":   {"deploymentId", "sovereignFqdn", "requestId"},
	"rotate": {"deploymentId", "sovereignFqdn", "requestId"},
	"revoke": {"keyId"},
	"probe":  {},

	"own-key-address": {},
	"own-key-inspect": {},
	"own-key-answer":  {},
	"own-key-route":   {},
	"own-key-make":    {},
	"own-key-disable": {"keyId"},
	"own-key-enable":  {"keyId"},
	"own-key-delete":  {"keyId"},

	verbAccessClose: {"deploymentId", "sovereignFqdn", "regions", "sources"},
	verbAccessRead:  {"deploymentId", "sovereignFqdn", "regions", "sources"},

	// storage_key.go reads the input of these.
	"storage-key-inspect": nil,
	"storage-key-disable": nil,
	"storage-key-delete":  nil,
}

// The verbs of the network access the creation opened for the parent.
const (
	verbAccessClose = "parent-access-close"
	verbAccessRead  = "parent-access-read"
)

// calls are the kinds of call of own-key-answer; "" is the call of probe.
var calls = map[string]bool{"": true, providers.CallIdentity: true, providers.CallMachines: true, providers.CallStorage: true}

// The value rules of the input keys. A value that breaks one is refused with
// the key's name, never with the value.
var (
	reDeploymentID = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9-]{0,63}$`)
	reFQDN         = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]*[a-z0-9])?(\.[a-z0-9]([a-z0-9-]*[a-z0-9])?)+$`)
	reToken        = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:-]{0,127}$`)
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	code := run(ctx, os.Args[1:], os.Stdin, os.Stdout, os.Stderr, providers.Get)
	stop()
	os.Exit(code)
}

// run is the command. get resolves the provider name to its adapter.
func run(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer, get func(string) (providers.CloudProvider, error)) (code int) {
	verb := ""
	var secrets []string
	fail := func(c int, format string, a ...any) int {
		line := strings.Join(strings.Fields(scrub(fmt.Sprintf(format, a...), secrets)), " ")
		_, _ = fmt.Fprintln(stderr, "provider-identity: "+line)
		return c
	}
	defer func() {
		if r := recover(); r != nil {
			code = fail(exitFailed, "%s: internal error: %v", verb, r)
		}
	}()

	if len(args) == 0 {
		return fail(exitFailed, "%s", usage)
	}
	verb = args[0]
	if _, ok := fields[verb]; !ok {
		verb = ""
		return fail(exitFailed, "%s", usage)
	}
	fs := flag.NewFlagSet("provider-identity", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	name := fs.String("provider", "", "the provider pack")
	candidate := fs.Bool("candidate", false, "use the own-key calls that nobody ran on this cloud yet")
	pack := fs.String("pack", "", "the folder of the pack, for the storage-key verbs")
	kind := fs.String("call", "", "the kind of call of own-key-answer")
	if err := fs.Parse(args[1:]); err != nil || fs.NArg() != 0 || strings.TrimSpace(*name) == "" ||
		!calls[*kind] || *kind != "" && verb != "own-key-answer" {
		return fail(exitFailed, "%s", usage)
	}
	cp, err := get(*name)
	if err != nil {
		return fail(exitFailed, "%s: the provider pack %q is not known", verb, *name)
	}
	if storage := strings.HasPrefix(verb, "storage-key-"); storage || *pack != "" {
		if !storage || *pack == "" || *candidate {
			return fail(exitFailed, "%s", usage)
		}
		return storageKey(ctx, cp, verb, *pack, stdin, stdout, &secrets, fail)
	}
	prober, canProbe := cp.(providers.KeyProber)
	manager, canMint := cp.(providers.IdentityManager)
	owner, canOwn := cp.(providers.OwnKeyManager)
	access, canClose := cp.(providers.ParentAccess)
	unproven, isCandidate := cp.(providers.OwnKeyCandidate)
	if *candidate {
		if canOwn = isCandidate; isCandidate {
			owner = unproven.OwnKeyCandidate()
		}
	}
	own := strings.HasPrefix(verb, "own-key-")
	can := canMint
	switch {
	case verb == "own-key-route":
		can = isCandidate
	case own:
		can = canOwn
	case verb == "probe":
		can = canProbe
	case verb == verbAccessClose || verb == verbAccessRead:
		can = canClose
	}
	if !can {
		return fail(exitUnsupported, "%s: not supported by the pack %s", verb, cp.Name())
	}

	req, keys, err := readRequest(stdin)
	if req != nil {
		secrets = values(req.Credentials)
	}
	if err != nil {
		return fail(exitFailed, "%s: standard input: %v", verb, err)
	}
	if err := checkRequest(verb, req, keys); err != nil {
		return fail(exitFailed, "%s: standard input: %v", verb, err)
	}

	ctx, cancel := context.WithTimeout(ctx, callLimit)
	defer cancel()
	in := providers.IdentityInput{
		Creds:         providers.ProviderCreds{Raw: req.Credentials},
		DeploymentID:  req.DeploymentID,
		SovereignFQDN: req.SovereignFQDN,
		KeyID:         req.KeyID,
		RequestID:     req.RequestID,
	}
	var answer any
	if own {
		a, made, err := ownKey(ctx, owner, unproven, verb, *kind, in)
		secrets = append(secrets, made...)
		var said *providers.OwnKeyError
		switch {
		case errors.Is(err, providers.ErrNotSupported):
			return fail(exitUnsupported, "%s: not supported by the pack %s", verb, cp.Name())
		case errors.As(err, &said) && ownKeyExit[said.Kind] != 0:
			return fail(ownKeyExit[said.Kind], "%s: %v", verb, err)
		case err != nil:
			return fail(exitFailed, "%s: %v", verb, err)
		}
		if err := write(stdout, a); err != nil {
			return fail(exitFailed, "%s: standard output: %v", verb, err)
		}
		return exitDone
	}
	switch verb {
	case "probe":
		accepted, err := prober.ProbeKey(ctx, in.Creds)
		if errors.Is(err, providers.ErrNotSupported) {
			return fail(exitUnsupported, "probe: not supported by the pack %s", cp.Name())
		}
		if err != nil {
			return fail(exitFailed, "probe: the state of the key is not known (neither live nor dead): %v", err)
		}
		if err := write(stdout, map[string]bool{"accepted": accepted}); err != nil {
			return fail(exitFailed, "probe: standard output: %v", err)
		}
		if !accepted {
			return exitRejected
		}
		return exitDone
	case "revoke":
		if err := manager.RevokeKey(ctx, in); err != nil {
			if errors.Is(err, providers.ErrNotSupported) {
				return fail(exitUnsupported, "revoke: not supported by the pack %s", cp.Name())
			}
			return fail(exitFailed, "revoke: %v", err)
		}
		answer = struct{}{}
	case verbAccessClose, verbAccessRead:
		answer, err = parentAccess(ctx, access, verb, providers.ParentAccessInput{Creds: in.Creds, DeploymentID: in.DeploymentID,
			SovereignFQDN: in.SovereignFQDN, Regions: req.Regions, Sources: req.Sources})
		if errors.Is(err, providers.ErrNotSupported) {
			return fail(exitUnsupported, "%s: not supported by the pack %s", verb, cp.Name())
		}
		if err != nil {
			return fail(exitFailed, "%s: what is open for the parent is not known: %v", verb, err)
		}
	default:
		call := manager.MintIdentity
		if verb == "rotate" {
			call = manager.RotateKey
		}
		out, err := call(ctx, in)
		secrets = append(secrets, values(out.Creds.Raw)...)
		if errors.Is(err, providers.ErrNotSupported) {
			return fail(exitUnsupported, "%s: not supported by the pack %s", verb, cp.Name())
		}
		if err != nil {
			return fail(exitFailed, "%s: %v", verb, err)
		}
		if strings.TrimSpace(out.Identity) == "" || strings.TrimSpace(out.KeyID) == "" || len(out.Creds.Raw) == 0 {
			return fail(exitFailed, "%s: the pack answered no identity, key id or credentials; repeat the call with the same requestId", verb)
		}
		answer = keyAnswer{out.Identity, out.KeyID, out.Creds.Raw}
	}
	if err := write(stdout, answer); err != nil {
		return fail(exitFailed, "%s: standard output: %v", verb, err)
	}
	return exitDone
}

// parentAccess runs one verb of the parent's network access and returns its
// answer.
func parentAccess(ctx context.Context, a providers.ParentAccess, verb string, in providers.ParentAccessInput) (any, error) {
	if verb == verbAccessClose {
		return struct{}{}, a.CloseParentAccess(ctx, in)
	}
	open, err := a.OpenParentAccess(ctx, in)
	if open == nil {
		open = []string{}
	}
	return map[string][]string{"open": open}, err
}

// ownKey runs one own-key verb and returns its answer. call is the kind of call
// of own-key-answer. secrets are the values
// of a key the call made, also of one it answers with an error.
func ownKey(ctx context.Context, m providers.OwnKeyManager, route providers.OwnKeyCandidate, verb, call string, in providers.IdentityInput) (answer any, secrets []string, err error) {
	switch verb {
	case "own-key-address":
		address, err := m.IdentityAddress(in.Creds)
		if err != nil {
			return nil, nil, err
		}
		if address == "" {
			return nil, nil, errors.New("the pack answered no address")
		}
		return map[string]string{"address": address}, nil, nil
	case "own-key-inspect":
		got, err := m.InspectOwnKeys(ctx, in.Creds)
		if err != nil {
			return nil, nil, err
		}
		if strings.TrimSpace(got.User) == "" {
			return nil, nil, errors.New("the pack answered no user")
		}
		return inspectAnswer(got), nil, nil
	case "own-key-answer":
		ask := m.AnswerToKey
		if call != "" {
			ask = func(ctx context.Context, creds providers.ProviderCreds) (bool, string, error) {
				return m.AnswerToCall(ctx, creds, call)
			}
		}
		ok, said, err := ask(ctx, in.Creds)
		if err != nil {
			return nil, nil, err
		}
		return struct {
			Accepted bool   `json:"accepted"`
			Answer   string `json:"answer"`
		}{ok, said}, nil, nil
	case "own-key-route":
		ok, said, err := route.OwnKeysPublished(ctx, in.Creds)
		if err != nil {
			return nil, nil, err
		}
		return struct {
			Published bool   `json:"published"`
			Answer    string `json:"answer"`
		}{ok, said}, nil, nil
	case "own-key-make":
		out, err := m.MakeOwnKey(ctx, in.Creds)
		secrets = values(out.Creds.Raw)
		if err != nil {
			return nil, secrets, err
		}
		if strings.TrimSpace(out.KeyID) == "" || len(out.Creds.Raw) == 0 {
			return nil, secrets, errors.New("the pack answered no key id or credentials; the cloud may hold a new key")
		}
		return keyAnswer{out.Identity, out.KeyID, out.Creds.Raw}, secrets, nil
	case "own-key-disable":
		err = m.DisableOwnKey(ctx, in.Creds, in.KeyID)
	case "own-key-enable":
		err = m.EnableOwnKey(ctx, in.Creds, in.KeyID)
	case "own-key-delete":
		err = m.DeleteOwnKey(ctx, in.Creds, in.KeyID)
	default:
		err = errors.New("no such verb")
	}
	return struct{}{}, nil, err
}

// keyAnswer is the answer of the verbs that make a key.
type keyAnswer struct {
	Identity    string            `json:"identity"`
	KeyID       string            `json:"keyId"`
	Credentials map[string]string `json:"credentials"`
}

// inspectAnswer is the answer of own-key-inspect. A time of last use the cloud
// did not answer is left out, never written as a zero time.
func inspectAnswer(got providers.OwnKeys) any {
	type keyLine struct {
		KeyID          string `json:"keyId"`
		Active         bool   `json:"active"`
		CreatedAt      string `json:"createdAt,omitempty"`
		LastUsedAt     string `json:"lastUsedAt,omitempty"`
		LastUsedUnread string `json:"lastUsedUnread,omitempty"`
		NoUse          bool   `json:"noUse,omitempty"`
	}
	at := func(t time.Time) string {
		if t.IsZero() {
			return ""
		}
		return t.UTC().Format(time.RFC3339)
	}
	keys := make([]keyLine, 0, len(got.Keys))
	for _, k := range got.Keys {
		l := keyLine{KeyID: k.ID, Active: k.Active, CreatedAt: at(k.CreatedAt), LastUsedAt: at(k.LastUsedAt), LastUsedUnread: k.LastUsedUnread}
		l.NoUse = l.LastUsedAt == "" && l.LastUsedUnread == providers.NoUseReported
		if l.LastUsedAt == "" && l.LastUsedUnread == "" {
			l.LastUsedUnread = "the cloud answered no time"
		}
		keys = append(keys, l)
	}
	return struct {
		User string    `json:"user"`
		Keys []keyLine `json:"keys"`
	}{got.User, keys}
}

// readRequest decodes standard input: one JSON object, nothing after it.
// keys are the top-level keys the object holds. A decode error is told by
// its kind and offset, never with the text of the input.
func readRequest(stdin io.Reader) (*request, map[string]bool, error) {
	raw, err := io.ReadAll(io.LimitReader(stdin, maxInput+1))
	if err != nil {
		return nil, nil, errors.New("cannot be read")
	}
	if len(raw) > maxInput {
		return nil, nil, fmt.Errorf("is longer than %d bytes", maxInput)
	}
	var top map[string]json.RawMessage
	if err := decodeOne(raw, &top); err != nil {
		return nil, nil, err
	}
	if top == nil {
		return nil, nil, errors.New("is not a JSON object")
	}
	var req request
	if err := decodeOne(raw, &req); err != nil {
		return nil, nil, err
	}
	keys := map[string]bool{}
	for k := range top {
		keys[k] = true
	}
	return &req, keys, nil
}

// decodeOne decodes the one JSON value of raw into v, refusing anything
// after the value. checkRequest refuses a key a verb does not take, by its
// exact name.
func decodeOne(raw []byte, v any) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	if err := dec.Decode(v); err != nil {
		var syn *json.SyntaxError
		var typ *json.UnmarshalTypeError
		switch {
		case errors.As(err, &syn):
			return fmt.Errorf("is not valid JSON (at byte %d)", syn.Offset)
		case errors.As(err, &typ) && typ.Field == "":
			return errors.New("is not a JSON object")
		case errors.As(err, &typ):
			return fmt.Errorf("the key %q has the wrong type", typ.Field)
		default:
			return errors.New("is not one JSON object")
		}
	}
	if dec.More() {
		return errors.New("holds more than one JSON value")
	}
	return nil
}

// checkRequest checks req against the keys verb takes: credentials and the
// keys of fields[verb] are required, every other key is refused.
func checkRequest(verb string, req *request, keys map[string]bool) error {
	if !keys["credentials"] || req.Credentials == nil {
		return errors.New("the key credentials (an object) is required")
	}
	for k := range req.Credentials {
		if !reToken.MatchString(k) {
			return errors.New("a credential key is not a name")
		}
	}
	allowed := map[string]bool{"credentials": true}
	for _, k := range fields[verb] {
		allowed[k] = true
		if !keys[k] {
			return fmt.Errorf("the key %s is required", k)
		}
	}
	var extra []string
	for k := range keys {
		if !allowed[k] {
			extra = append(extra, k)
		}
	}
	if len(extra) > 0 {
		sort.Strings(extra)
		return fmt.Errorf("%s does not take the key %s", verb, strings.Join(extra, ", "))
	}
	checks := []struct {
		key, value string
		re         *regexp.Regexp
	}{
		{"deploymentId", req.DeploymentID, reDeploymentID},
		{"sovereignFqdn", req.SovereignFQDN, reFQDN},
		{"requestId", req.RequestID, reToken},
		{"keyId", req.KeyID, reToken},
	}
	for _, c := range checks {
		if allowed[c.key] && !c.re.MatchString(c.value) {
			return fmt.Errorf("the value of %s does not match %s", c.key, c.re)
		}
	}
	if allowed["regions"] {
		for _, r := range req.Regions {
			if !reToken.MatchString(r.Code) || r.CloudRegion != "" && !reToken.MatchString(r.CloudRegion) {
				return errors.New("a value of regions is not a name")
			}
		}
		return providers.ParentAccessInput{Regions: req.Regions, Sources: req.Sources}.Check()
	}
	return nil
}

// write prints v as one line of JSON in one write.
func write(stdout io.Writer, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	_, err = stdout.Write(append(b, '\n'))
	return err
}

// values are the non-empty values of m.
func values(m map[string]string) []string {
	var out []string
	for _, v := range m {
		if v != "" {
			out = append(out, v)
		}
	}
	return out
}

// scrub cuts every value of secrets out of line, as it is and in the forms an
// error text may quote it in (Go and JSON string escapes, URL escapes), the
// longest first, so that a value inside another is not left half cut.
func scrub(line string, secrets []string) string {
	var forms []string
	for _, v := range secrets {
		q := strconv.Quote(v)
		j, _ := json.Marshal(v)
		forms = append(forms, v, q[1:len(q)-1], string(j[1:len(j)-1]), url.PathEscape(v), url.QueryEscape(v))
	}
	sort.Slice(forms, func(i, j int) bool { return len(forms[i]) > len(forms[j]) })
	for _, f := range forms {
		if f != "" {
			line = strings.ReplaceAll(line, f, redacted)
		}
	}
	return line
}
