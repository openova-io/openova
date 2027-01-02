// sovereign-acceptance — ADR-0015 D9: function is the acceptance criterion.
//
//	sovereign-acceptance run      [flags]   drive J1..J5 against a live Sovereign
//	sovereign-acceptance discover [flags]   read-only: resolve Org/Env/Regions + probe every endpoint the run uses
//	sovereign-acceptance mint-session --key <pem|-> --issuer <url> [--email e] [--tier viewer]
//	sovereign-acceptance waf-proof [--region id]  the hourly firewall proof: WAF-1 and WAF-2 for each WebApplicationFirewall, written to its status
//	sovereign-acceptance outside-addresses <region>.json...  the outside addresses of the control planes, from what was read of each region
//	sovereign-acceptance record-complete --manifest <gates.json> <record.json>  a passed record names every required check its run owes
//
// Exit codes of run and discover: 0 PASS, 1 FAIL, 2 usage or a gate manifest
// that cannot be used, 3 harness error, 4 NOT-MEASURED (the discovery could not
// reach the Sovereign after its retries; no record is written).
//
// See tests/acceptance/sovereign/README.md.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/session"
	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/suite"
)

func main() {
	os.Exit(dispatch(os.Args[1:]))
}

// dispatch runs the subcommand args[0] with the rest of args and returns the
// exit code.
func dispatch(args []string) int {
	if len(args) < 1 {
		usage()
		return 2
	}
	switch args[0] {
	case "mint-session":
		return mint(args[1:])
	case "run", "discover":
		return run(args[0], args[1:])
	case "waf-proof":
		return wafProof(args[1:])
	case "outside-addresses":
		return outside(args[1:])
	case "record-complete":
		return recordComplete(args[1:])
	default:
		usage()
		return 2
	}
}

func usage() {
	fmt.Fprintln(os.Stderr, "usage: sovereign-acceptance run|discover|mint-session|waf-proof|outside-addresses|record-complete [flags]  (see README.md)")
}

// outside prints the outside addresses of the regions' control planes for the
// gate job that dials them from outside. It uses the function of the checks
// NET-G01 and NET-G02, so the job dials exactly what they judge. It exits 2,
// with nothing on standard output, when a region has no address.
func outside(files []string) int {
	if err := suite.WriteOutsideAddresses(files, os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "outside-addresses:", err)
		return 2
	}
	return 0
}

// recordComplete judges whether a record names every required check that its
// run owes. It exits 0 when it does, 1 when a passed record lacks one, with one
// line for each, and 2 when a file cannot be read or an argument is wrong.
func recordComplete(args []string) int {
	fs := flag.NewFlagSet("record-complete", flag.ContinueOnError)
	manifest := fs.String("manifest", "", "the gate manifest of the run as JSON (scripts/acceptance-gate.py export)")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *manifest == "" || fs.NArg() != 1 {
		fmt.Fprintln(os.Stderr, "usage: sovereign-acceptance record-complete --manifest <gates.json> <record.json>")
		return 2
	}
	complete, err := suite.JudgeRecordComplete(*manifest, fs.Arg(0), os.Stdout)
	if err != nil {
		fmt.Fprintln(os.Stderr, "record-complete:", err)
		return 2
	}
	if !complete {
		return 1
	}
	return 0
}

// proveWAFs is the hourly firewall proof; a test replaces it.
var proveWAFs = suite.ProveWAFs

// wafProof runs the hourly firewall proof once in the cluster of the Pod's own
// account: WAF-1 and WAF-2 for each WebApplicationFirewall, whose status it
// writes. It exits 0 when every firewall was proven and written, whatever the
// proof gave, and 1 when the firewalls could not be read or a status could not
// be written.
func wafProof(args []string) int {
	fs := flag.NewFlagSet("waf-proof", flag.ContinueOnError)
	region := fs.String("region", env("ACCEPT_REGION_A", "self"), "the id of the region the proof runs in, for its log")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := proveWAFs(ctx, *region, os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "waf-proof:", err)
		return 1
	}
	return 0
}

func mint(args []string) int {
	fs := flag.NewFlagSet("mint-session", flag.ExitOnError)
	keyPath := fs.String("key", "", "PEM private key of the Sovereign's handover signer ('-' = stdin)")
	issuer := fs.String("issuer", "", "session issuer, = the Sovereign's CATALYST_PIN_ISSUER (https://console.<fqdn>)")
	email := fs.String("email", "emrah.baysal@openova.io", "owner email")
	ttl := fs.Duration("ttl", 3*time.Hour, "session lifetime")
	tier := fs.String("tier", "owner", "the session's tier: owner, or viewer for a person outside sovereign-admins")
	_ = fs.Parse(args)
	var pemBytes []byte
	var err error
	if *keyPath == "-" {
		pemBytes, err = io.ReadAll(os.Stdin)
	} else {
		pemBytes, err = os.ReadFile(*keyPath)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "mint-session:", err)
		return 2
	}
	k, err := session.ParseKey(pemBytes)
	if err != nil {
		fmt.Fprintln(os.Stderr, "mint-session:", err)
		return 2
	}
	tok, err := session.Mint(k, session.Claims{Issuer: *issuer, Email: *email, TTL: *ttl, Tier: *tier})
	if err != nil {
		fmt.Fprintln(os.Stderr, "mint-session:", err)
		return 2
	}
	fmt.Print(tok)
	return 0
}

func env(k, def string) string {
	if v := strings.TrimSpace(os.Getenv(k)); v != "" {
		return v
	}
	return def
}

// journeysNamed reports whether the run names its journeys, by the flag or by
// the variable. An empty --journeys names none, and none is run.
func journeysNamed(fs *flag.FlagSet) bool {
	named := env("ACCEPT_JOURNEYS", "") != ""
	fs.Visit(func(f *flag.Flag) { named = named || f.Name == "journeys" })
	return named
}

func run(mode string, args []string) int {
	fs := flag.NewFlagSet(mode, flag.ExitOnError)
	cfg := suite.Config{}
	fs.StringVar(&cfg.Env, "env", env("ACCEPT_ENV", ""), "environment label as named in the UAT header, e.g. hw307")
	fs.StringVar(&cfg.Console, "console", env("ACCEPT_CONSOLE", ""), "console base URL (default https://console.<env>.omani.works)")
	fs.StringVar(&cfg.DeploymentID, "deployment", env("ACCEPT_DEPLOYMENT_ID", ""), "deployment id (default: GET /api/v1/sovereign/self)")
	fs.StringVar(&cfg.KubeconfigA, "kubeconfig-a", env("ACCEPT_KUBECONFIG_A", ""), "kubeconfig of the region that starts as Primary")
	fs.StringVar(&cfg.KubeconfigB, "kubeconfig-b", env("ACCEPT_KUBECONFIG_B", ""), "kubeconfig of the region that starts as Standby (refused with the capability single-region)")
	fs.StringVar(&cfg.RegionA, "region-a", env("ACCEPT_REGION_A", ""), "region id A (default: first region of the topology)")
	fs.StringVar(&cfg.RegionB, "region-b", env("ACCEPT_REGION_B", ""), "region id B (default: second region of the topology; refused with the capability single-region)")
	fs.StringVar(&cfg.WorkloadKubeconfig, "workload-kubeconfig", env("ACCEPT_WORKLOAD_KUBECONFIG", ""), "kubeconfig of a region that runs Applications and no control plane; given together with --workload-region and --workload-class")
	fs.StringVar(&cfg.WorkloadRegion, "workload-region", env("ACCEPT_WORKLOAD_REGION", ""), "region id of --workload-kubeconfig")
	fs.StringVar(&cfg.WorkloadClass, "workload-class", env("ACCEPT_WORKLOAD_CLASS", ""), "class file of the checkout that --workload-kubeconfig is judged against (check NET-G17)")
	fs.StringVar(&cfg.Org, "org", env("ACCEPT_ORG", ""), "Organization (default: the Sovereign's own internal Organization)")
	fs.StringVar(&cfg.Environment, "environment", env("ACCEPT_ENVIRONMENT", ""), "Environment (default: the Org's only multi-region Environment; with the capability single-region or a workload region its only one-region Environment)")
	fs.StringVar(&cfg.Blueprint, "blueprint", env("ACCEPT_BLUEPRINT", "bp-wordpress-tenant"), "Blueprint under test")
	fs.StringVar(&cfg.AppName, "name", env("ACCEPT_APP_NAME", ""), "Application name (default accept-<unix-ts>)")
	fs.StringVar(&cfg.RegionIPs, "region-ips", env("ACCEPT_REGION_IPS", ""), "region→public IPs map for the DNS assertion: '<regionA>=ip,ip;<regionB>=ip'")
	fs.StringVar(&cfg.Journeys, "journeys", env("ACCEPT_JOURNEYS", ""), "comma list of journeys to run (default J1,J2,J3,J4,J5; J1,J2,J5 with the capability single-region or a workload region)")
	fs.DurationVar(&cfg.InstallTimeout, "install-timeout", envDur("ACCEPT_INSTALL_TIMEOUT", 25*time.Minute), "J1 convergence timeout")
	fs.DurationVar(&cfg.MoveTimeout, "move-timeout", envDur("ACCEPT_MOVE_TIMEOUT", 20*time.Minute), "J3/J4 convergence timeout")
	fs.DurationVar(&cfg.DeleteTimeout, "delete-timeout", envDur("ACCEPT_DELETE_TIMEOUT", 10*time.Minute), "J5 removal timeout")
	fs.DurationVar(&cfg.CommitBudget, "commit-budget", envDur("ACCEPT_COMMIT_BUDGET", 5*time.Second), "max wall time of one WordPress write (ADR-0004 sync commit must not block)")
	fs.BoolVar(&cfg.InsecureAppTLS, "insecure-app-tls", envBool("ACCEPT_INSECURE_APP_TLS"), "skip TLS verification for the app FQDN (staging certificates)")
	fs.StringVar(&cfg.WPTablePrefix, "wp-table-prefix", env("ACCEPT_WP_TABLE_PREFIX", "wp_"), "WordPress table prefix")
	fs.StringVar(&cfg.DNSServer, "dns-server", env("ACCEPT_DNS_SERVER", ""), "resolver for the DNS assertion, host[:port] (default: system)")
	fs.StringVar(&cfg.RunIn, "run-in", env("ACCEPT_RUN_IN", "cloud"), "where the suite runs: local, cloud or self (a Job inside a Sovereign); it selects the gate checks by their runs_in list")
	fs.StringVar(&cfg.Manifest, "manifest", env("ACCEPT_MANIFEST", ""), "gate manifest as JSON (scripts/acceptance-gate.py export); empty: no gate check runs")
	fs.StringVar(&cfg.CandidateID, "candidate-id", env("ACCEPT_CANDIDATE_ID", ""), "candidate this run certifies (empty: the record certifies nothing)")
	fs.StringVar(&cfg.RepoRoot, "repo-root", env("ACCEPT_REPO_ROOT", "."), "checkout of the commit under test; its HEAD is the record's candidate.commit")
	fs.StringVar(&cfg.Capabilities, "capabilities", env("ACCEPT_CAPABILITIES", ""), "comma list of capability flags this run declares, e.g. multi-region; single-region runs the suite on one region")
	fs.StringVar(&cfg.NodesRequested, "nodes-requested", env("ACCEPT_NODES_REQUESTED", ""), "nodes the deployment request asked for, per region id: '<regionA>=6,<regionB>=6' (empty: checks FND-G03, CLD-G14 and CLD-G16 fail)")
	fs.StringVar(&cfg.ProvidersRequested, "providers-requested", env("ACCEPT_PROVIDERS_REQUESTED", ""), "provider the deployment request names, per region id: '<regionA>=huawei,<regionB>=aws' (empty: every region must report the provider of the first; an installation in two clouds must state it)")
	fs.StringVar(&cfg.HoldHours, "hold-hours", env("ACCEPT_HOLD_HOURS", ""), "hours of the pause before the parent's release the deployment request asked for (releaseAfterHours), 1 to 24 (empty: none; check SOV-G02 then fails on a recorded pause)")
	fs.StringVar(&cfg.PreviousDeploymentID, "previous-deployment-id", env("ACCEPT_PREVIOUS_DEPLOYMENT_ID", ""), "the deployment whose wipe this fire follows; give it with --previous-wipe-orphans (checks FND-G13, CLD-G14 and CLD-G16)")
	fs.StringVar(&cfg.PreviousWipeOrphans, "previous-wipe-orphans", env("ACCEPT_PREVIOUS_WIPE_ORPHANS", ""), "resources of that deployment that a listing of the cloud account still found after the wipe (checks FND-G13, CLD-G14 and CLD-G16 pass on 0)")
	fs.StringVar(&cfg.Preflight, "preflight", env("ACCEPT_PREFLIGHT", ""), "what the flight checklist counted before the fire: '<UTC time>;<kind>=<used>/<allowed>/<left>,...', a number or - (check FND-G13)")
	fs.StringVar(&cfg.SuiteImageDigest, "suite-image-digest", env("ACCEPT_SUITE_IMAGE_DIGEST", ""), "run in self: the digest of the image that the Job runs, sha256:<64 hex>; the record carries it")
	fs.IntVar(&cfg.WaitForReleaseMinutes, "wait-for-release", envInt("ACCEPT_WAIT_FOR_RELEASE", 30), "run in self: minutes to wait until every HelmRelease runs the chart version its spec names")
	fs.StringVar(&cfg.ReportName, "report-name", env("ACCEPT_REPORT_NAME", "conformance"), "run in self: the name of the ClusterPolicyReport that the run writes")
	fs.StringVar(&cfg.Release, "release", env("ACCEPT_RELEASE", ""), "run in self: the release the Sovereign runs (RELEASE_RUNNING_VERSION of the ConfigMap flux-system/sovereign-release); the report carries it as its label catalyst.openova.io/release, and has no such label when it is empty")
	fs.StringVar(&cfg.APIPortOutside, "api-port-outside", env("ACCEPT_API_PORT_OUTSIDE", ""), "what a dial of port 6443 of every control-plane address gave from a machine in no list of the firewall: '<address>=<outcome>,...', an outcome of open, timeout, refused or error (check NET-G02)")
	fs.StringVar(&cfg.PeerPortsOutside, "peer-ports-outside", env("ACCEPT_PEER_PORTS_OUTSIDE", ""), "what a dial of ports 2379 and 12379 of every control-plane address gave from a machine in no list of the firewall: '<address>:<port>=<outcome>,...' ([<address>]:<port> for IPv6), an outcome of open, timeout, refused or error (check NET-G01)")
	fs.StringVar(&cfg.ParentCustody, "parent-custody", env("ACCEPT_PARENT_CUSTODY", ""), "a file with the parent's answer of GET /api/v1/deployments/{id}/custody, read after the hand-over (check SOV-G08)")
	fs.StringVar(&cfg.Part, "part", env("ACCEPT_PART", ""), "one: the run before the parent release, which writes a partial record; two: the run after it, without a login to a cluster; empty: the whole run")
	fs.StringVar(&cfg.Partial, "partial", env("ACCEPT_PARTIAL", ""), "part two: the partial record of part one")
	fs.StringVar(&cfg.PartialSHA256, "partial-sha256", env("ACCEPT_PARTIAL_SHA256", ""), "part two: the seal of the partial record, the SHA-256 of its finished bytes (64 hexadecimal digits)")
	fs.StringVar(&cfg.OwnerMailbox, "owner-mailbox", env("ACCEPT_OWNER_MAILBOX_FILE", ""), "part two: the file of the gate's own mailbox, one JSON object (README: The two parts)")
	fs.StringVar(&cfg.OldLogins, "old-logins", env("ACCEPT_OLD_LOGINS", ""), "part two: the folder with the logins the parent had, one *.kubeconfig per region: each is tried, must be refused, and is deleted at the end")
	fs.StringVar(&cfg.ParentConsole, "parent-console", env("ACCEPT_PARENT_CONSOLE", ""), "part two: the parent's console with its path prefix; the owner signs in there to read the custody report")
	fs.DurationVar(&cfg.ChainWait, "chain-wait", envDur("ACCEPT_CHAIN_WAIT", 2*time.Hour), "part two: how long to wait for the end of the hand-over chain")
	fs.BoolVar(&cfg.Record, "record", false, "write docs/ledger/acceptance/<env>-<runid>.json")
	fs.StringVar(&cfg.RecordDir, "record-dir", env("ACCEPT_RECORD_DIR", "docs/ledger/acceptance"), "where --record writes")
	fs.BoolVar(&cfg.KeepOnFail, "keep-on-fail", envBool("ACCEPT_KEEP_ON_FAIL"), "skip J5 cleanup when an earlier journey failed (leave the app for debugging)")
	_ = fs.Parse(args)
	if !journeysNamed(fs) {
		cfg.Journeys = suite.DefaultJourneysFor(cfg)
	}
	cfg.Session = os.Getenv("CATALYST_SESSION")
	cfg.ReadOnly = mode == "discover"
	switch suite.RunIn(cfg.RunIn) {
	case suite.RunInLocal, suite.RunInCloud, suite.RunInSelf:
	default:
		fmt.Fprintln(os.Stderr, "--run-in must be local, cloud or self")
		return 2
	}

	ends := []os.Signal{os.Interrupt}
	if cfg.Part == "two" {
		// A cancelled job ends with SIGTERM: part two still removes its
		// Application and deletes the old logins.
		ends = append(ends, syscall.SIGTERM)
	}
	ctx, stop := signal.NotifyContext(context.Background(), ends...)
	defer stop()
	res, err := suite.Execute(ctx, cfg, os.Stdout)
	if err != nil {
		fmt.Fprintln(os.Stderr, "FATAL:", err)
	}
	return exitCode(res, err)
}

// exitCode is the exit code of a run: 0 PASS, 1 FAIL, 2 a gate manifest that
// cannot be used, 3 a harness error (also a part two that does not join, or whose
// chain did not complete: it writes no record), 4 NOT-MEASURED (the discovery could not
// reach the Sovereign; the run wrote no record).
func exitCode(res *suite.Run, err error) int {
	switch {
	case errors.Is(err, suite.ErrManifest):
		return 2
	case err != nil:
		return 3
	case res.Result == suite.NotMeasured:
		return 4
	case res.RunIn == string(suite.RunInSelf):
		// A run in self fails only when it cannot run. A failed check is in its
		// report, and the Job that ran it ends without an error.
		return 0
	case res.Result != suite.Pass:
		return 1
	}
	return 0
}

func envDur(k string, def time.Duration) time.Duration {
	if v := os.Getenv(k); v != "" {
		if d, err := time.ParseDuration(v); err == nil {
			return d
		}
	}
	return def
}

func envInt(k string, def int) int {
	if v := strings.TrimSpace(os.Getenv(k)); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			return n
		}
	}
	return def
}

func envBool(k string) bool {
	v := strings.ToLower(os.Getenv(k))
	return v == "1" || v == "true" || v == "yes"
}
