// Command flight-sweep lists what a wiped deployment left in every cloud it ran
// in, and the DNS names of it that still answer (dns.go). It only reads.
//
//	flight-sweep -vars <variables document> [-vars <the next cloud's>]...
//	flight-sweep -headroom <report>
//	flight-sweep -value <report> -log <pre-flight log> -at <time>
//	flight-sweep -nodes <request body>
//
// A document is a deployment's tofu.auto.tfvars.json; a deployment has one per
// cloud. Its keys provider, sovereign_fqdn and deployment_id name the
// deployment, the cloud_region of its first region the region, and every key
// with a string value goes to the provider as a credential. The document holds no
// key of a cloud (ADR-0080): TF_VAR_<name> in the environment gives each value
// that it lacks, as tofu takes it; without the keys the cloud is not measured.
// region_count_total
// and regions_total_json, which a deployment on several clouds has, are its
// record: the number of its regions and the provider of each. The report is
// printed as JSON on standard output:
//
//	{"clouds": [{"provider", "namePrefix", "leftoverCount", "kinds"}, ...],
//	 "dns_records": {"kind", "asked", "leftovers"}}
//
// clouds has one report per document, in their order, and nothing adds the
// clouds up. dns_records is counted once: a name belongs to the Sovereign and
// to no cloud. Exit codes: 0 nothing was left; 1 leftovers were found; 2 usage
// error, or a document cannot be read or lacks one of the three keys, or two
// documents are of one cloud or of different Sovereigns; 3 not measured (the
// record names a cloud that no document is of, or counts a region whose cloud it
// does not name, a provider is unknown, has no leftover lister, a listing
// failed, or a DNS name could not be asked). With several clouds the worst code counts, in the order
// 2, 3, 1, 0, and 2 and 3 print no report: a cloud that was not read is never
// reported beside one that was.
// The two outputs made of a report are in preflight.go, -nodes in nodes.go.
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers"
	_ "github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers/all"
)

const usage = "usage: flight-sweep -vars <variables document>... | -headroom <report> | " +
	"-value <report> -log <pre-flight log> -at <time> | -nodes <request body>"

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr, providers.Get, systemAsker().countDNS))
}

// paths is a flag that may be given more than once.
type paths []string

func (p *paths) String() string     { return strings.Join(*p, " ") }
func (p *paths) Set(v string) error { *p = append(*p, v); return nil }

// document is one variables document.
type document struct {
	provider string
	lister   providers.LeftoverLister
	spec     providers.LeftoverSpec
	record   record
}

// record is what a document says of the whole deployment: the cloud of each
// region that it names, and how many regions there are.
type record struct {
	clouds []string
	total  int
}

// cloudReport is the listing of one cloud; report is what the program prints.
type cloudReport struct {
	Provider      string `json:"provider"`
	NamePrefix    string `json:"namePrefix"`
	LeftoverCount *int   `json:"leftoverCount"`
	Kinds         []kind `json:"kinds"`
}

type report struct {
	Clouds []cloudReport `json:"clouds"`
	DNS    *dnsKind      `json:"dns_records"`
}

func run(args []string, stdout, stderr io.Writer, get func(string) (providers.CloudProvider, error),
	countDNS func(context.Context, string) (*dnsKind, error)) int {
	fail := func(code int, format string, a ...any) int {
		_, _ = fmt.Fprintf(stderr, "flight-sweep: "+format+"\n", a...)
		return code
	}
	fs := flag.NewFlagSet("flight-sweep", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var vars paths
	fs.Var(&vars, "vars", "a variables document (tofu.auto.tfvars.json) of the deployment, one per cloud")
	headroomOf := fs.String("headroom", "", "judge the room that this report leaves in each cloud")
	valueOf := fs.String("value", "", "print the pre-flight value of this report")
	log := fs.String("log", "", "with -value: the log of the pre-flight script")
	at := fs.String("at", "", "with -value: when the report was measured")
	nodesOf := fs.String("nodes", "", "print the machines per region that this request body asks for")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	modes := 0
	for _, given := range []bool{len(vars) > 0, *headroomOf != "", *valueOf != "", *nodesOf != ""} {
		if given {
			modes++
		}
	}
	if modes != 1 || fs.NArg() != 0 || (*valueOf != "") != (*log != "" && *at != "") {
		return fail(2, usage)
	}
	switch {
	case *headroomOf != "":
		return headroom(*headroomOf, stdout, fail)
	case *valueOf != "":
		return value(*valueOf, *log, *at, stdout, fail)
	case *nodesOf != "":
		return nodes(*nodesOf, stdout, get, fail)
	}
	return list(vars, stdout, get, countDNS, fail)
}

func list(vars []string, stdout io.Writer, get func(string) (providers.CloudProvider, error),
	countDNS func(context.Context, string) (*dnsKind, error), fail func(int, string, ...any) int) int {
	docs := make([]document, 0, len(vars))
	seen := map[string]bool{}
	for _, path := range vars {
		d, err := readDocument(path)
		if err != nil {
			return fail(2, "%v", err)
		}
		if seen[d.provider] {
			return fail(2, "two documents are of the cloud %s", d.provider)
		}
		seen[d.provider] = true
		if len(docs) > 0 && (d.spec.DeploymentID != docs[0].spec.DeploymentID || d.spec.SovereignFQDN != docs[0].spec.SovereignFQDN) {
			return fail(2, "%s is of another deployment than %s", path, vars[0])
		}
		docs = append(docs, d)
	}
	code := 0
	for i, d := range docs {
		if named := len(d.record.clouds); named < d.record.total {
			code = fail(3, "not measured: %s counts %d regions and names the cloud of %d", vars[i], d.record.total, named)
		}
		for _, cloud := range d.record.clouds {
			if !seen[cloud] {
				seen[cloud] = true
				code = fail(3, "not measured: the cloud %s was not asked: %s names it and no document of it was given", cloud, vars[i])
			}
		}
	}
	for i := range docs {
		p, err := get(docs[i].provider)
		if err != nil {
			code = fail(3, "not measured: %v", err)
			continue
		}
		lister, ok := p.(providers.LeftoverLister)
		if !ok {
			code = fail(3, "not measured: provider %q has no leftover lister", docs[i].provider)
			continue
		}
		docs[i].lister = lister
	}
	if code != 0 {
		return code
	}
	var out report
	left := 0
	for _, d := range docs {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
		rep, err := d.lister.ListLeftovers(ctx, d.spec)
		cancel()
		if err != nil {
			code = fail(3, "not measured: %s: %v", d.provider, err)
			continue
		}
		n := rep.LeftoverCount()
		left += n
		c := cloudReport{Provider: d.provider, NamePrefix: rep.NamePrefix, LeftoverCount: &n, Kinds: []kind{}}
		for _, k := range rep.Kinds {
			used := k.Used
			c.Kinds = append(c.Kinds, kind{LeftoverKind: k, Used: &used})
		}
		out.Clouds = append(out.Clouds, c)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	dns, err := countDNS(ctx, docs[0].spec.SovereignFQDN)
	if err != nil {
		code = fail(3, "not measured: dns_records: %v", err)
	}
	if code != 0 {
		return code
	}
	out.DNS = dns
	text, _ := json.MarshalIndent(out, "", "  ")
	_, _ = fmt.Fprintf(stdout, "%s\n", text)
	if left+len(dns.Leftovers) > 0 {
		return 1
	}
	return 0
}

// readFile reads a file that the caller names on the command line.
func readFile(path string) ([]byte, error) {
	return fs.ReadFile(os.DirFS(filepath.Dir(path)), filepath.Base(path))
}

// identity is what names the deployment of a document.
var identity = []string{"provider", "sovereign_fqdn", "deployment_id"}

// readDocument reads one variables document.
func readDocument(path string) (document, error) {
	data, err := readFile(path)
	if err != nil {
		return document{}, err
	}
	var doc map[string]any
	if err := json.Unmarshal(data, &doc); err != nil {
		return document{}, fmt.Errorf("%s is not a JSON object: %v", path, err)
	}
	raw := map[string]string{}
	for k, v := range doc {
		if s, ok := v.(string); ok {
			raw[k] = s
		}
	}
	for _, kv := range os.Environ() {
		name, value, _ := strings.Cut(kv, "=")
		name, ours := strings.CutPrefix(name, "TF_VAR_")
		// What names the deployment is the document's alone.
		if ours && raw[name] == "" && !slices.Contains(identity, name) {
			raw[name] = value
		}
	}
	for _, k := range identity {
		if strings.TrimSpace(raw[k]) == "" {
			return document{}, fmt.Errorf("the document has no %s", k)
		}
	}
	region := ""
	regions, _ := doc["regions"].([]any)
	rec, err := readRecord(data, raw["provider"], len(regions))
	if err != nil {
		return document{}, fmt.Errorf("%s: %w", path, err)
	}
	if len(regions) > 0 {
		if first, ok := regions[0].(map[string]any); ok {
			region, _ = first["cloud_region"].(string)
		}
	}
	return document{provider: raw["provider"], record: rec, spec: providers.LeftoverSpec{
		DeploymentID: raw["deployment_id"], SovereignFQDN: raw["sovereign_fqdn"], CloudRegion: region,
		Creds: providers.ProviderCreds{Raw: raw},
	}}, nil
}

// readRecord reads the record of the deployment. A document that lists no region
// of the whole deployment names the cloud of its own regions alone.
func readRecord(data []byte, provider string, own int) (record, error) {
	var doc struct {
		Total   int    `json:"region_count_total"`
		Regions string `json:"regions_total_json"`
	}
	if err := json.Unmarshal(data, &doc); err != nil {
		return record{}, fmt.Errorf("the record of the deployment cannot be read: %w", err)
	}
	if strings.TrimSpace(doc.Regions) == "" {
		return record{clouds: slices.Repeat([]string{provider}, own), total: doc.Total}, nil
	}
	var regions []struct {
		Provider string `json:"provider"`
	}
	if err := json.Unmarshal([]byte(doc.Regions), &regions); err != nil {
		return record{}, fmt.Errorf("regions_total_json is no list of regions: %w", err)
	}
	rec := record{total: max(doc.Total, len(regions))}
	for _, r := range regions {
		if r.Provider != "" {
			rec.clouds = append(rec.clouds, r.Provider)
		}
	}
	return rec, nil
}
