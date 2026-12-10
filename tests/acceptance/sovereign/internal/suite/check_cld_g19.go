package suite

// Check CLD-G19: one PostgreSQL server of a cloud pack, made, bound and
// deleted through the Git path a sovereign-admin uses (CLD-222).
//
// The check commits a PostgresInstance (the definition
// postgresinstances.compose.openova.io) to the region's folder of the
// Sovereign's Git host, exactly as check CLD-G04 commits a node pool. The
// definition's default Composition makes one unit Workspace of
// infra/providers/<pack>/day2/postgresinstance, which makes the server, one
// database owned by its own role, and writes the binding of contract postgres
// v1 (platform/_capabilities/postgres.yaml) to OpenBao at the database's
// binding path.
//
// The binding is for a namespace the check makes, g19-<run>: its service
// account reads the binding through OpenBao as every workload does (role
// workload, audience openbao), and the capability probe of the contract
// (core/cmd/capability-probe, probe postgres-v1) reads the keys as files
// mounted by the Secrets Store CSI driver, connects to the server the status
// names over TLS as the database's owner, writes and reads back a row and
// finds that the role owns the database. The removal commit deletes the
// PostgresInstance: the Workspace and the binding are gone.
//
// A pack offers the server when its profile lists postgresinstance under
// spec.day2.contracts (infra/providers/<pack>/profile.yaml). The local pack
// does not (a local Sovereign's databases are the CloudNativePG clusters of
// its Blueprints), so on a local Sovereign step 1 fails with that reason and
// nothing is made.
//
// The steps:
//
//  1. read the inputs: the Sovereign's pack and domain, the pack's offer, the
//     folder of the region, the definition's default Composition and its one
//     Workspace module, the keys of the contract and a free name;
//  2. make the namespace and its service account and commit the
//     PostgresInstance; the PostgresInstance and its Workspace become Synced
//     and Ready, the status names the server and the one database, and the
//     namespace's service account reads the binding;
//  3. the capability probe, with the binding mounted from OpenBao, connects
//     to the server the status names, over TLS, as the database's owner;
//  4. commit the removal; the PostgresInstance and the Workspace are gone and
//     the binding is absent;
//  5. delete the namespace.
//
// Steps 4 and 5 run whenever the commit, or the namespace, was made, so a
// failed step leaves nothing behind.

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/retry"
)

const cldG19ID = "CLD-G19"

const (
	cldG19Instances = "postgresinstances.compose.openova.io"
	cldG19Kind      = "PostgresInstance"
	cldG19Offer     = "postgresinstance"      // the name of the offer in a profile's spec.day2.contracts
	cldG19Module    = "day2/postgresinstance" // the unit module of the pack
	cldG19Alias     = "g19"
	cldG19SA        = "g19"
	cldG19Database  = "g19"
	cldG19Owner     = "g19_owner"
	cldG19Mount     = "/bindings/g19"
	cldG19Probe     = "postgres-v1"
	cldG19Contract  = "platform/_capabilities/postgres.yaml"
	cldG19Version   = "v1"
	cldG19SSLMode   = "require" // the mode the module writes: TLS, the server's certificate not verified
)

var cldG19Steps = [...]string{
	1: "Read the inputs: the pack offers postgresinstance, the definition's default Composition and its module, the contract keys and a free name",
	2: "Commit a PostgresInstance; it and its unit Workspace become Ready, the status names the server and the database, and the consumer namespace reads the binding",
	3: "The capability probe, with the binding mounted from OpenBao, connects over TLS as the database's owner and writes and reads back a row",
	4: "Commit the removal; the Workspace and the binding are gone",
	5: "Delete the consumer namespace",
}

// cldG19Day2 is the one line of a profile that lists the day-2 offers of the
// pack. The reader is strict: the profiles' own layout and nothing else, so a
// change of layout fails here instead of reading a different list.
var cldG19Day2 = regexp.MustCompile(`^  day2: \{contracts: \[([a-z][a-z0-9]*(, [a-z][a-z0-9]*)*)?\]\}$`)

// cldG19HostName is a host name the status may give instead of an address.
var cldG19HostName = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]*[a-z0-9])?(\.[a-z0-9]([a-z0-9-]*[a-z0-9])?)*$`)

// cldG19PortText is a port written as text, with no sign and no leading zero.
var cldG19PortText = regexp.MustCompile(`^[1-9][0-9]{0,4}$`)

type cldG19Check struct {
	kubectl        kubectlFunc
	wait, interval time.Duration
	probe          time.Duration
	git            *retry.Policy
}

func init() {
	RegisterCheck(cldG19Check{kubectl: kube.Region.Run, wait: cldG04Wait, interval: cldG04Interval,
		probe: 6 * time.Minute, git: retry.Default()})
}

func (cldG19Check) ID() string { return cldG19ID }

// cldG19Server is what one run makes.
type cldG19Server struct {
	provider, fqdn, regionID string
	name, ns, key, path      string
	file, changeID           string // the file and the change it is committed by, named in its annotation
	keys                     []string
	image                    string // the probe's, read from the chart of bp-capability-probe
	made, sent               bool
	host, port               string // as the status names them once Ready
}

// g04 is check CLD-G04 with this check's kubectl and Git policy: the reads,
// the commit and the module of the default Composition are the node pool's.
func (c cldG19Check) g04() cldG04Check {
	return cldG04Check{kubectl: c.kubectl, wait: c.wait, interval: c.interval, git: c.git}
}

// g18 is check CLD-G18 with this check's kubectl, waits and Git policy: the
// probe Pod and the removal commit are the object bucket's. The two checks
// hold the same fields, so the one converts to the other.
func (c cldG19Check) g18() cldG18Check {
	return cldG18Check(c)
}

func (c cldG19Check) Run(ctx context.Context, cc *CheckContext, rec StepRecorder) error {
	if len(cc.Regions) == 0 {
		return errors.New("the run has no region")
	}
	if cc.RepoRoot == "" {
		return errors.New("the run has no checkout of the tree to read the pack's profile from")
	}
	region := cc.Regions[0]
	skip := func(from, to int, reason string) {
		for n := from; n <= to; n++ {
			rec.Skip(fmt.Sprintf("%s.%d", cldG19ID, n), cldG19Steps[n], reason)
		}
	}
	p := &cldG19Server{}
	if !checkStep(rec, cldG19ID, 1, cldG19Steps[1], func(ev Evidence) (err error) {
		*p, err = c.inputs(ctx, cc.RepoRoot, region, time.Now(), ev)
		return err
	}) {
		skip(2, 5, "step 1 must pass first")
		return nil
	}
	if checkStep(rec, cldG19ID, 2, cldG19Steps[2], func(ev Evidence) error { return c.create(ctx, region, p, ev) }) {
		checkStep(rec, cldG19ID, 3, cldG19Steps[3], func(ev Evidence) error { return c.probeServer(ctx, region, p, ev) })
	} else {
		skip(3, 3, "step 2 must pass first")
	}
	if p.sent {
		checkStep(rec, cldG19ID, 4, cldG19Steps[4], func(ev Evidence) error { return c.removeServer(ctx, region, p, ev) })
	} else {
		skip(4, 4, "step 2 sent no commit, so there is nothing to remove")
	}
	if p.made {
		checkStep(rec, cldG19ID, 5, cldG19Steps[5], func(ev Evidence) error { return c.deleteNamespace(ctx, region, p, ev) })
	} else {
		skip(5, 5, "step 2 made no namespace")
	}
	return nil
}

// inputs is step 1.
func (c cldG19Check) inputs(ctx context.Context, root string, region kube.Region, now time.Time, ev Evidence) (cldG19Server, error) {
	g := c.g04()
	var p cldG19Server
	vars, err := g.data(ctx, region, "flux-system", "sovereign-variables")
	if err != nil {
		return p, err
	}
	p.provider, p.fqdn = vars["PROVIDER"], vars["SOVEREIGN_FQDN"]
	ev["provider"], ev["fqdn"] = p.provider, p.fqdn
	if !cldG04Pack.MatchString(p.provider) {
		return p, fmt.Errorf("PROVIDER of ConfigMap flux-system/sovereign-variables is %q, not the name of a provider pack", p.provider)
	}
	if !cldG04FQDN.MatchString(p.fqdn) {
		return p, fmt.Errorf("SOVEREIGN_FQDN of ConfigMap flux-system/sovereign-variables is %q, not a domain name", p.fqdn)
	}
	offers, err := cldG19Offers(root, p.provider)
	if err != nil {
		return p, err
	}
	ev["day2"] = offers
	if !slices.Contains(offers, cldG19Offer) {
		return p, fmt.Errorf("the pack %s does not offer %s (infra/providers/%s/profile.yaml spec.day2.contracts): it has no unit module %s and no Composition postgresinstance-native, and check %s measures a cloud pack only", p.provider, cldG19Offer, p.provider, cldG19Module, cldG19ID)
	}
	contract, err := os.ReadFile(filepath.Clean(filepath.Join(root, filepath.FromSlash(cldG19Contract))))
	if err != nil {
		return p, err
	}
	if p.keys, err = cldG18Keys(contract, cldG19Version); err != nil {
		return p, fmt.Errorf("%s: %v", cldG19Contract, err)
	}
	ev["keys"] = p.keys
	values, err := os.ReadFile(filepath.Clean(filepath.Join(root, filepath.FromSlash(cldG18Values))))
	if err != nil {
		return p, err
	}
	if p.image, err = cldG18ProbeImage(values); err != nil {
		return p, fmt.Errorf("%s: %v", cldG18Values, err)
	}
	ev["image"] = p.image
	ks, err := g.object(ctx, region, "get", cldG04Kustom, "sovereign-region", "-n", "flux-system", "-o", "json")
	if err != nil {
		return p, err
	}
	folder := ks.Str("spec", "path")
	m := cldG04Folder.FindStringSubmatch(folder)
	if m == nil || m[1] != p.fqdn {
		return p, fmt.Errorf("the Kustomization flux-system/sovereign-region applies %q, want ./clusters/%s/regions/<region-id>", folder, p.fqdn)
	}
	p.regionID = m[2]
	comp, module, err := g.module(ctx, region, p.provider, cldG19Instances, cldG19Kind, cldG19Module, "server's")
	ev["composition"], ev["module"] = comp, module
	if err != nil {
		return p, err
	}
	p.name = cldG19Name(NewRunID(now))
	p.ns = p.name
	p.key = p.ns + "/shared/binding-" + cldG19Alias + "/e1"
	p.path = "clusters/" + p.fqdn + "/regions/" + p.regionID + "/platform/infrastructure/postgresinstances/" + p.name + ".yaml"
	ev["name"], ev["namespace"], ev["binding_path"], ev["path"] = p.name, p.ns, cldG18Prefix+p.key, p.path
	for _, a := range [][]string{
		{"get", cldG19Instances, p.name, "-n", cldG04NS, "--ignore-not-found", "-o", "json"},
		{"get", cldG04Workspaces, p.name, "-n", cldG04NS, "--ignore-not-found", "-o", "json"},
		{"get", "namespace", p.ns, "--ignore-not-found", "-o", "json"},
	} {
		o, err := g.object(ctx, region, a...)
		if err != nil {
			return p, err
		}
		if o != nil {
			return p, fmt.Errorf("the %s %s exists before the check made it", a[1], p.name)
		}
	}
	p.changeID = cldG04ChangeID(now)
	p.file = cldG19File(p.name, p.key, p.changeID)
	return p, nil
}

// cldG19Offers reads the day-2 offers of the pack: the list
// spec.day2.contracts of infra/providers/<pack>/profile.yaml. A pack with no
// profile offers nothing.
func cldG19Offers(root, provider string) ([]string, error) {
	b, err := os.ReadFile(filepath.Clean(filepath.Join(root, "infra", "providers", provider, "profile.yaml")))
	if errors.Is(err, os.ErrNotExist) {
		return []string{}, nil
	}
	if err != nil {
		return nil, err
	}
	offers, err := cldG19Contracts(b)
	if err != nil {
		return nil, fmt.Errorf("infra/providers/%s/profile.yaml: %v", provider, err)
	}
	return offers, nil
}

// cldG19Contracts reads the list of the one line "  day2: {contracts: [...]}"
// of a profile.
func cldG19Contracts(b []byte) ([]string, error) {
	var found []string
	n := 0
	for _, line := range strings.Split(string(b), "\n") {
		if !strings.HasPrefix(strings.TrimSpace(line), "day2:") {
			continue
		}
		n++
		m := cldG19Day2.FindStringSubmatch(line)
		if m == nil {
			return nil, fmt.Errorf("the line %q is not \"  day2: {contracts: [<offer>, ...]}\"", line)
		}
		found = []string{}
		if m[1] != "" {
			found = strings.Split(m[1], ", ")
		}
	}
	if n != 1 {
		return nil, fmt.Errorf("it holds %d lines day2, want one", n)
	}
	return found, nil
}

// cldG19Name is the run's PostgresInstance name and namespace: g19-<hhmmss>-<4>
// of the run ID 20060102t150405z-abcd.
func cldG19Name(runID string) string {
	id := strings.ToLower(runID)
	return "g19-" + id[9:15] + "-" + id[17:]
}

// cldG19File is the PostgresInstance the check commits: the smallest server
// of one zone, one database owned by its own role, its binding for the run's
// namespace, the label Flux applies by and the change ID, as check CLD-G04
// writes them.
func cldG19File(name, key, changeID string) string {
	return "apiVersion: " + cldG04API + "\n" +
		"kind: " + cldG19Kind + "\n" +
		"metadata:\n" +
		"  name: " + name + "\n" +
		"  namespace: " + cldG04NS + "\n" +
		"  labels:\n" +
		"    app.kubernetes.io/managed-by: flux\n" +
		"  annotations:\n" +
		"    catalyst.openova.io/change-id: \"" + changeID + "\"\n" +
		"spec:\n" +
		"  version: \"17\"\n" +
		"  size: small\n" +
		"  storageGiB: 40\n" +
		"  highAvailability: false\n" +
		"  backupRetentionDays: 7\n" +
		"  databases:\n" +
		"    - name: " + cldG19Database + "\n" +
		"      owner: " + cldG19Owner + "\n" +
		"      binding:\n" +
		"        path: " + cldG18Prefix + key + "\n"
}

// create is step 2.
func (c cldG19Check) create(ctx context.Context, region kube.Region, p *cldG19Server, ev Evidence) error {
	if _, err := c.kubectl(region, ctx, nil, "create", "namespace", p.ns); err != nil {
		return err
	}
	p.made = true
	if _, err := c.kubectl(region, ctx, nil, "-n", p.ns, "create", "serviceaccount", cldG19SA); err != nil {
		return err
	}
	id := p.changeID
	ev["change_id"] = id
	change := map[string]string{"operation": "create", "path": p.path, "content": base64.StdEncoding.EncodeToString([]byte(p.file))}
	p.sent = true
	if _, err := c.g04().commit(ctx, region, change, fmt.Sprintf("Create PostgreSQL server %s of gate check %s", p.name, cldG19ID), id, ev); err != nil {
		return err
	}
	if err := c.await(ctx, region, p, true, ev); err != nil {
		return err
	}
	return secInjectCheck{kubectl: c.kubectl}.bao(ctx, region, ev, p.ns, cldG19SA, "openbao", "workload", "get", p.key, "", "ok")
}

// await waits until the PostgresInstance and its Workspace are Ready (made)
// or both gone (not made).
func (c cldG19Check) await(ctx context.Context, region kube.Region, p *cldG19Server, made bool, ev Evidence) error {
	start, failed := time.Now(), 0
	last, err := poll(ctx, c.wait, c.interval, func() (bool, string, error) {
		pi, err := c.g04().object(ctx, region, "get", cldG19Instances, p.name, "-n", cldG04NS, "--ignore-not-found", "-o", "json")
		if err != nil {
			failed++
			return false, "a read failed: " + err.Error(), nil
		}
		ws, err := c.g04().object(ctx, region, "get", cldG04Workspaces, p.name, "-n", cldG04NS, "--ignore-not-found", "-o", "json")
		if err != nil {
			failed++
			return false, "a read failed: " + err.Error(), nil
		}
		if !made {
			return pi == nil && ws == nil, fmt.Sprintf("PostgresInstance present=%t, Workspace present=%t%s", pi != nil, ws != nil, cldG18Says(ws)), nil
		}
		state, done := cldG19State(p, pi, ws)
		return done, state, nil
	})
	ev["after"], ev["observed"], ev["failed_reads"] = time.Since(start).Round(time.Second).String(), last, failed
	if made {
		ev["host"], ev["port"] = p.host, p.port
	}
	return err
}

// cldG19State judges one look at a made PostgresInstance and its Workspace;
// once both are Ready and the status names the server and the one database,
// it keeps the host and the port in p.
func cldG19State(p *cldG19Server, pi, ws kube.Object) (string, bool) {
	if pi == nil {
		return "the PostgresInstance is not there yet", false
	}
	piState, piReady := cldG04Conditions(pi)
	if ws == nil {
		return "PostgresInstance " + piState + ", no Workspace yet", false
	}
	wsState, wsReady := cldG04Conditions(ws)
	state := "PostgresInstance " + piState + ", Workspace " + wsState
	external := cldG04NS + "-" + p.name
	host := pi.Str("status", "host")
	port, portOK := cldG19Port(pi.Get("status", "port"))
	switch {
	case ws.Str("metadata", "labels", cldG04Composite) != p.name:
		return state + fmt.Sprintf("; the Workspace's label %s is %q, want %q", cldG04Composite, ws.Str("metadata", "labels", cldG04Composite), p.name), false
	case ws.Str("metadata", "labels", cldG18Class) != "unit":
		return state + fmt.Sprintf("; the Workspace's label %s is %q, want \"unit\"", cldG18Class, ws.Str("metadata", "labels", cldG18Class)), false
	case ws.Str("metadata", "annotations", cldG18External) != external:
		return state + fmt.Sprintf("; the Workspace's annotation %s is %q, want %q", cldG18External, ws.Str("metadata", "annotations", cldG18External), external), false
	case !piReady || !wsReady:
		return state, false
	case !cldG19IsHost(host):
		return state + fmt.Sprintf("; status.host %q is not an address or a host name", host), false
	case !portOK:
		return state + fmt.Sprintf("; status.port %v is not a port", pi.Get("status", "port")), false
	}
	if err := cldG19Databases(pi.Get("status", "databases"), cldG18Prefix+p.key); err != nil {
		return state + "; " + err.Error(), false
	}
	p.host, p.port = host, port
	return state + fmt.Sprintf("; server %s:%s, database %s owned by %s", host, port, cldG19Database, cldG19Owner), true
}

// cldG19IsHost holds for an IPv4 address and a host name: the probe prints
// host:port, which an IPv6 address, written with colons in every form,
// would make ambiguous.
func cldG19IsHost(host string) bool {
	if net.ParseIP(host) != nil {
		return !strings.Contains(host, ":")
	}
	return cldG19HostName.MatchString(host) && len(host) <= 253
}

// cldG19Port reads status.port, a number or its text, as the decimal text of
// a port of 1 to 65535.
func cldG19Port(v any) (string, bool) {
	var n float64
	switch x := v.(type) {
	case float64:
		n = x
	case int:
		n = float64(x)
	case int64:
		n = float64(x)
	case json.Number:
		f, err := x.Float64()
		if err != nil {
			return "", false
		}
		n = f
	case string:
		if !cldG19PortText.MatchString(x) {
			return "", false
		}
		i, err := strconv.Atoi(x)
		if err != nil {
			return "", false
		}
		n = float64(i)
	default:
		return "", false
	}
	if n != math.Trunc(n) || n < 1 || n > 65535 {
		return "", false
	}
	return strconv.Itoa(int(n)), true
}

// cldG19Databases checks status.databases: exactly the one database of the
// file, its owner and its binding path.
func cldG19Databases(v any, path string) error {
	list, ok := v.([]any)
	if !ok {
		return fmt.Errorf("status.databases is %v, not a list", v)
	}
	if len(list) != 1 {
		return fmt.Errorf("status.databases holds %d entries, want one", len(list))
	}
	m, _ := list[0].(map[string]any)
	d := kube.Object(m)
	if d.Str("name") != cldG19Database || d.Str("owner") != cldG19Owner || d.Str("bindingPath") != path {
		return fmt.Errorf("status.databases[0] is {name %q, owner %q, bindingPath %q}, want {name %q, owner %q, bindingPath %q}",
			d.Str("name"), d.Str("owner"), d.Str("bindingPath"), cldG19Database, cldG19Owner, path)
	}
	return nil
}

// probeServer is step 3: the probe Pod of the contract, its binding mounted
// from OpenBao as every consumer mounts one. The probe connects to the host
// and the port of the binding; the line it prints must name those the status
// names.
func (c cldG19Check) probeServer(ctx context.Context, region kube.Region, p *cldG19Server, ev Evidence) error {
	objects := cldG18ProbeObjects(p.ns, cldG19SA, cldG19Probe, cldG19Mount, cldG18Prefix+p.key, p.image, p.keys)
	phase, line, err := c.g18().runProbe(ctx, region, p.ns, objects, ev)
	if err != nil {
		return err
	}
	want := regexp.MustCompile(`^PROBE pass ` + regexp.QuoteMeta(cldG19Probe) + ` connected to ` + regexp.QuoteMeta(p.host) + `:` + regexp.QuoteMeta(p.port) +
		`/` + cldG19Database + ` as ` + cldG19Owner + ` over TLS \(sslmode ` + cldG19SSLMode + `\), wrote and read back a row, the role owns the database$`)
	if phase != "Succeeded" || !want.MatchString(line) {
		return fmt.Errorf("the probe Pod ended %s and printed %q, want the probe to connect to %s:%s/%s as %s over TLS (sslmode %s), write and read back a row and find the role owns the database",
			phase, line, p.host, p.port, cldG19Database, cldG19Owner, cldG19SSLMode)
	}
	return nil
}

// removeServer is step 4.
func (c cldG19Check) removeServer(ctx context.Context, region kube.Region, p *cldG19Server, ev Evidence) error {
	cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), cldG04Cleanup)
	defer cancel()
	attempts := 0
	err := c.git.Do(cleanup, func() (retry.Kind, error) {
		attempts++
		return c.g18().removeFile(cleanup, region, p.path, fmt.Sprintf("Remove PostgreSQL server %s of gate check %s", p.name, cldG19ID), ev)
	})
	ev["attempts"] = attempts
	if err != nil {
		return err
	}
	wait := Evidence{}
	ev["wait"] = wait
	if err := c.await(context.WithoutCancel(ctx), region, p, false, wait); err != nil {
		return err
	}
	// Step 4 runs only after a commit was sent, which step 2 sends after it
	// made the namespace and its service account, so the account to read as
	// exists.
	read := Evidence{}
	ev["binding"] = read
	return secInjectCheck{kubectl: c.kubectl}.bao(context.WithoutCancel(ctx), region, read, p.ns, cldG19SA, "openbao", "workload", "get", p.key, "", "absent")
}

// deleteNamespace is step 5.
func (c cldG19Check) deleteNamespace(ctx context.Context, region kube.Region, p *cldG19Server, ev Evidence) error {
	cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), cldG18Cleanup)
	defer cancel()
	_, err := c.kubectl(region, cleanup, nil, "delete", "namespace", p.ns, "--wait=false", "--ignore-not-found")
	ev["namespace"] = p.ns
	return err
}
