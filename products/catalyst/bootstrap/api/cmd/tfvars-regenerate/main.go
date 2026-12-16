// Command tfvars-regenerate writes the variables file of a deployment again
// from its record, with the engine's own code (work package CLD-094, gate
// check CLD-G12).
//
// Usage: tfvars-regenerate -record <deployment record> -dir <working directory> [-providers <dir>]
//
// The record is the deployment's <id>.json in the engine's deployments
// directory. The directory holds tofu.auto.tfvars.json, the variables file the
// deployment was last applied with (the kept file). The file is written again
// in place, so give the command a copy of the working directory.
//
// The request is the record's: every field that the record holds comes from
// it. A record holds every field of the request but the credentials; those
// are read from the kept file, under the key that writeTfvars writes each one
// to, the way the wipe reads the cloud credentials back from it. The
// credentials are not named: a string field that the record does not give
// back is one, and its key is found by writing a probe file with writeTfvars
// (see credentials). A record written before the record kept the other
// settings lacks them; type kept below names them with their keys, and they
// are read from the kept file when the record holds them empty. The request
// is then validated, as Provision validates it, against the cloud profiles
// of -providers (the providers directory, by default the engine image's), and
// provisioner.WriteTfvars
// writes the file, checking the adapter's variables against the module
// contract of the same directory. Of that directory the command reads
// _contract/cloudprofile.schema.json, _contract/contract.json and
// <pack>/profile.yaml; gate check CLD-G12 packs them (pack-providers of
// scripts/check-zero-change-plan.sh), and TestZeroChangePlanPack fails on a
// file read that the check does not pack. The values that
// writeTfvars reads from the environment (the parent address, the repository
// address, and the branch and the address lists when the kept file has none)
// come from this process's environment: run the command where the engine runs.
// So does the parent's own variables document (the ConfigMap
// flux-system/sovereign-variables, SOV-810): the command reads it ONCE, with
// the same reader and the same in-cluster client as the engine, and writes
// the file from that one read, as the engine does for a run. The reader is
// wired at start; a process that cannot build the client refuses to run and
// says what is missing, it never writes the file of a parent without a
// document.
//
// Standard output gets one line per top-level key whose value differs from the
// kept file, sorted: "changed <key>", "added <key>" or "removed <key>". No
// value is printed, because the file holds credentials. Exit codes: 0 the file
// was written; 2 usage error, the reader of the parent's variables document is
// not wired, or the record, the kept file or that document cannot be read;
// 3 the engine refused the request or could not write the file.
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strconv"
	"strings"

	"k8s.io/client-go/kubernetes"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/jobauth"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providersapi"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/provisioner"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/store"

	// Validate resolves the provider of the request through the adapter
	// registry, which is empty until the adapters register themselves.
	_ "github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers/all"
)

// tfvarsName is the variables file of a working directory.
const tfvarsName = "tofu.auto.tfvars.json"

// kept holds the request fields that are not credentials and that a record
// written before the record kept them does not hold, under the keys of the
// variables file that writeTfvars writes them to (Variables also gives
// HANDOVER_AUTO, SOVEREIGN_TIME_ZONE and the MAIL_ keys). A field of kept that
// is a string has the name of its request field. A record keeps every field
// that is not a credential: TestTheRecordKeepsEveryFieldButTheCredentials
// fails on one that it does not keep.
type kept struct {
	BcpTopology         string         `json:"bcp_topology"`
	AdminCIDRs          []string       `json:"admin_cidrs"`
	ConsoleIsolation    string         `json:"console_isolation_enabled"`
	SharedPostgres      string         `json:"enable_shared_pg"`
	QATest              string         `json:"qa_test_session_enabled"`
	QAFixturesNamespace string         `json:"qa_fixtures_namespace"`
	QAOrganization      string         `json:"qa_organization"`
	ClusterMeshName     string         `json:"cluster_mesh_name"`
	ClusterMeshID       int            `json:"cluster_mesh_id"`
	GitopsBranch        string         `json:"gitops_branch"`
	Variables           map[string]any `json:"variables"`
}

func main() {
	os.Exit(start(jobauth.InCluster, os.Args[1:], os.Stdout, os.Stderr))
}

// start wires the two readers of the parent the engine wires (cmd/api), over
// the one in-cluster client newClient gives, and runs the command. A reader
// that cannot be wired is exit code 2 with what is missing: the command never
// runs as if the parent had no variables document (SOV-810).
func start(newClient func() (kubernetes.Interface, error), args []string, stdout, stderr io.Writer) int {
	// CLD-162: the installation documents of the parent, read as the engine
	// reads them: the command runs where the engine runs.
	provisioner.WireInstallations(providersapi.FromCluster(newClient))
	if err := provisioner.WireOwnVariablesFrom(newClient); err != nil {
		_, _ = fmt.Fprintf(stderr, "tfvars-regenerate: refuses to run: %v\n", err)
		return 2
	}
	return run(args, stdout, stderr)
}

func run(args []string, stdout, stderr io.Writer) int {
	fail := func(code int, format string, a ...any) int {
		_, _ = fmt.Fprintf(stderr, "tfvars-regenerate: "+format+"\n", a...)
		return code
	}
	// ctx is the command's root: one invocation, no deadline of its own (the
	// read of the parent's document has its own bound).
	ctx := context.Background()
	fs := flag.NewFlagSet("tfvars-regenerate", flag.ContinueOnError)
	fs.SetOutput(stderr)
	recordPath := fs.String("record", "", "the deployment record, <id>.json of the deployments directory")
	dir := fs.String("dir", "", "a copy of the deployment's working directory, holding "+tfvarsName)
	packs := fs.String("providers", provisioner.ProvidersDir, "the providers directory whose cloud profiles and module contract the engine reads")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *recordPath == "" || *dir == "" || *packs == "" || fs.NArg() != 0 {
		return fail(2, "usage: tfvars-regenerate -record <deployment record> -dir <working directory> [-providers <dir>]")
	}
	provisioner.ProvidersDir = *packs
	var rec store.Record
	if err := readJSON(*recordPath, &rec); err != nil {
		return fail(2, "record: %v", err)
	}
	if strings.TrimSpace(rec.ID) == "" {
		return fail(2, "record: %s has no id", *recordPath)
	}
	path := filepath.Join(*dir, tfvarsName)
	var before map[string]any
	if err := readJSON(path, &before); err != nil {
		return fail(2, "kept file: %v", err)
	}
	var k kept
	if err := readJSON(path, &k); err != nil {
		return fail(2, "kept file: %v", err)
	}
	// The parent's own variables document, read once: every write below, the
	// probe files of credentialKeys included, is made from this one read.
	own, found, err := provisioner.ReadParentDocument(ctx)
	if err != nil {
		return fail(2, "the parent's variables document: %v", err)
	}
	req, err := rebuild(ctx, rec, k, before, &provisioner.OwnDocResult{Own: own, Found: found})
	if err != nil {
		return fail(3, "%v", err)
	}
	if err := provisioner.WriteTfvars(ctx, *dir, req); err != nil {
		return fail(3, "write %s: %v", path, err)
	}
	var after map[string]any
	if err := readJSON(path, &after); err != nil {
		return fail(3, "read the written file again: %v", err)
	}
	for _, line := range differences(before, after) {
		_, _ = fmt.Fprintln(stdout, line)
	}
	return 0
}

// rebuild is the request that the command writes the file for: the record's,
// completed from the kept file, validated as Provision validates it. doc is
// the one read of the parent's own variables document that every file of the
// request is written from.
func rebuild(ctx context.Context, rec store.Record, k kept, file map[string]any, doc *provisioner.OwnDocResult) (provisioner.Request, error) {
	req := fromRecord(rec)
	fill(&req, k)
	req.OwnDoc = doc
	if strings.TrimSpace(req.Installation) == "" {
		// CLD-162: a record from before the installation values became inputs
		// of the module names none: the one the server's configuration names,
		// else the single document of the pack on the parent.
		name, _, err := provisioner.DeploymentInstallation(ctx, provisioner.ResolveProvider(&req), "")
		if err != nil {
			return req, fmt.Errorf("the installation of the record: %v", err)
		}
		req.Installation = name
	}
	if err := credentials(ctx, &req, file); err != nil {
		return req, fmt.Errorf("find the keys of the credentials: %v", err)
	}
	if err := req.Validate(); err != nil {
		return req, fmt.Errorf("the engine refuses the request of the record: %v", err)
	}
	return req, nil
}

// fromRecord is the request that a record gives back.
func fromRecord(rec store.Record) provisioner.Request {
	req := rec.Request.ToProvisionerRequest()
	req.DeploymentID = rec.ID
	return req
}

// fill sets on req, from the kept file, each field of type kept that the
// record holds empty. A record written before the record kept these fields
// holds none of them; for a newer one the kept file, written from the same
// request, gives the value the engine derived from the empty field, so the
// file comes out the same.
func fill(req *provisioner.Request, k kept) {
	str := func(field *string, value string) {
		if *field == "" {
			*field = value
		}
	}
	str(&req.BcpTopology, k.BcpTopology)
	str(&req.QAFixturesNamespace, k.QAFixturesNamespace)
	str(&req.QAOrganization, k.QAOrganization)
	str(&req.ClusterMeshName, k.ClusterMeshName)
	str(&req.GitopsBranch, k.GitopsBranch)
	variable := func(key string) string { s, _ := k.Variables[key].(string); return s }
	str(&req.SovereignTimeZone, variable("SOVEREIGN_TIME_ZONE"))
	if req.AdminCIDRs == nil {
		req.AdminCIDRs = k.AdminCIDRs
	}
	if req.ConsoleIsolationEnabled == nil && k.ConsoleIsolation != "" {
		on := k.ConsoleIsolation == "true"
		req.ConsoleIsolationEnabled = &on
	}
	req.EnableSharedPostgres = req.EnableSharedPostgres || k.SharedPostgres == "true"
	req.QATestEnabled = req.QATestEnabled || k.QATest == "true"
	if req.ClusterMeshID == 0 {
		req.ClusterMeshID = k.ClusterMeshID
	}
	if auto := variable("HANDOVER_AUTO"); req.FireCutoverOnHandover == nil && auto != "" {
		on := auto == "true"
		req.FireCutoverOnHandover = &on
	}
	if req.MailRelay == nil && variable("MAIL_MODE") == "relay" {
		req.MailRelay = &provisioner.MailRelay{Host: variable("MAIL_RELAY_HOST"), Port: variable("MAIL_RELAY_PORT"), From: variable("MAIL_FROM")}
	}
}

// credential is one credential of a request: the string field with index
// field, or, when key is not empty, the key of the credentials map.
type credential struct {
	field int
	key   string
}

// credentials sets on req every credential from the kept file, under the key
// that credentialKeys finds for it. A credential is always the kept file's:
// the record holds none, only the marker of a redacted value. A field that
// writeTfvars does not write for this request keeps the record's value. The
// record's credentials map holds the keys with markers only, so it is
// dropped: it gets only the keys the kept file holds (a marker left in it
// would be sent to the cloud as a credential).
func credentials(ctx context.Context, req *provisioner.Request, file map[string]any) error {
	keys, err := credentialKeys(ctx, *req)
	if err != nil {
		return err
	}
	req.Credentials = nil
	rv := reflect.ValueOf(req).Elem()
	for c, key := range keys {
		s, _ := file[key].(string)
		if c.key != "" {
			req.SetCredential(c.key, s)
			continue
		}
		rv.Field(c.field).SetString(s)
	}
	return nil
}

// mapKeys returns the keys of the credentials map that a request of the
// provider of req may carry: the keys the stored record holds, the credential
// fields of the effective cloud profile and the operator's own keys, sorted.
// A record written before the credentials map existed holds none.
func mapKeys(req provisioner.Request) []string {
	set := map[string]bool{}
	for key := range req.Credentials {
		set[key] = true
	}
	if profile, err := provisioner.EffectiveProfile(req.Provider, req.Installation); err == nil {
		for _, f := range profile.Spec.Credentials.Fields {
			set[f.Key] = true
		}
	}
	for _, key := range provisioner.ServerOnlyCredentialKeys {
		set[key] = true
	}
	out := make([]string, 0, len(set))
	for key := range set {
		out = append(out, key)
	}
	sort.Strings(out)
	return out
}

// credentialKeys returns, by credential, the key of the variables file that
// writeTfvars writes each credential of req to. The credentials are the
// fields that unheld returns and the keys that mapKeys returns. Each is given
// a probe value of its own, writeTfvars writes a probe file for the request
// in a temporary directory, and the top-level key that holds the probe value
// of a credential is its key (the first in sorted order, when several hold
// it). The probe file holds no credential, because a probe value stands in
// for each one, and it is removed.
func credentialKeys(ctx context.Context, req provisioner.Request) (map[credential]string, error) {
	fields := unheld()
	names := mapKeys(req)
	pv := reflect.ValueOf(&req).Elem()
	for _, i := range fields {
		pv.Field(i).SetString(probeValue(i))
	}
	req.Credentials = map[string]string{}
	for n, key := range names {
		req.Credentials[key] = probeValue(-1 - n)
	}
	tmp, err := os.MkdirTemp("", "tfvars-regenerate-")
	if err != nil {
		return nil, err
	}
	defer func() { _ = os.RemoveAll(tmp) }()
	if err := provisioner.WriteTfvars(ctx, tmp, req); err != nil {
		return nil, err
	}
	var written map[string]any
	if err := readJSON(filepath.Join(tmp, tfvarsName), &written); err != nil {
		return nil, err
	}
	keyOf := map[string]string{} // probe value -> key
	for key, value := range written {
		if s, ok := value.(string); ok {
			if old, seen := keyOf[s]; !seen || key < old {
				keyOf[s] = key
			}
		}
	}
	out := map[credential]string{}
	for _, i := range fields {
		if key, ok := keyOf[probeValue(i)]; ok {
			out[credential{field: i}] = key
		}
	}
	for n, name := range names {
		if key, ok := keyOf[probeValue(-1-n)]; ok {
			out[credential{key: name}] = key
		}
	}
	return out, nil
}

// unheld returns the indexes of the string fields of the request that a
// record does not give back and that type kept does not name: a request with
// each of them set loses the value through store.Redact and fromRecord,
// because the record holds the field redacted or not at all.
func unheld() []int {
	named := map[string]bool{}
	kt := reflect.TypeOf(kept{})
	for i := 0; i < kt.NumField(); i++ {
		named[kt.Field(i).Name] = true
	}
	t := reflect.TypeOf(provisioner.Request{})
	var full provisioner.Request
	fv := reflect.ValueOf(&full).Elem()
	var strs []int
	for i := 0; i < t.NumField(); i++ {
		if f := t.Field(i); f.IsExported() && f.Type.Kind() == reflect.String && !named[f.Name] {
			fv.Field(i).SetString(probeValue(i))
			strs = append(strs, i)
		}
	}
	back := reflect.ValueOf(fromRecord(store.Record{ID: full.DeploymentID, Request: store.Redact(full)}))
	var out []int
	for _, i := range strs {
		if back.Field(i).String() != fv.Field(i).String() {
			out = append(out, i)
		}
	}
	return out
}

// probeValue is the value that field i of the request carries in a probe.
func probeValue(i int) string {
	return "tfvars-regenerate-probe-" + strconv.Itoa(i)
}

// differences names the top-level keys whose value differs between the kept
// file and the written one, sorted.
func differences(before, after map[string]any) []string {
	var out []string
	for key, value := range after {
		old, ok := before[key]
		switch {
		case !ok:
			out = append(out, "added "+key)
		case !reflect.DeepEqual(old, value):
			out = append(out, "changed "+key)
		}
	}
	for key := range before {
		if _, ok := after[key]; !ok {
			out = append(out, "removed "+key)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		return strings.SplitN(out[i], " ", 2)[1] < strings.SplitN(out[j], " ", 2)[1]
	})
	return out
}

func readJSON(path string, into any) error {
	raw, err := os.ReadFile(filepath.Clean(path))
	if err != nil {
		return err
	}
	if err := json.Unmarshal(raw, into); err != nil {
		return fmt.Errorf("%s is not the expected JSON: %v", path, err)
	}
	return nil
}
