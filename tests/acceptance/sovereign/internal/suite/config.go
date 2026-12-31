package suite

import "time"

// Config is everything a run needs. Secrets (Session) come from the
// environment only and are never written to output or the JSON record.
type Config struct {
	Env          string
	Console      string
	DeploymentID string
	Session      string `json:"-"`

	KubeconfigA, KubeconfigB string
	RegionA, RegionB         string
	// The workload region: a region that runs Applications and no control
	// plane. The three are given together or not at all (workload_region.go);
	// WorkloadClass is the path of a class file in the checkout under test.
	WorkloadKubeconfig, WorkloadRegion, WorkloadClass string

	Org, Environment, Blueprint, AppName string
	RegionIPs                            string
	Journeys                             string

	InstallTimeout, MoveTimeout, DeleteTimeout, CommitBudget time.Duration

	InsecureAppTLS bool   // skip TLS verification of the APP FQDN only (staging LE certs)
	WPTablePrefix  string // WordPress table prefix for the replica SELECTs (default wp_)
	DNSServer      string // resolver for the DNS assertion (default: system resolver)

	// The gate checks. Manifest is the JSON export of docs/ledger/gates.yaml;
	// when it is empty no check is selected. Capabilities is a comma list.
	RunIn, Manifest, CandidateID, RepoRoot, Capabilities string
	// NodesRequested is what the deployment request asked for:
	// "<region id>=<nodes>,<region id>=<nodes>". Checks FND-G03, CLD-G14
	// and CLD-G16 read it.
	NodesRequested string
	// ProvidersRequested is the provider the deployment request names per region:
	// "<region id>=<provider>,<region id>=<provider>". Step D0.11 compares each
	// region with it. An installation in two clouds must state it; when it is
	// empty every region must report the provider of the first one.
	ProvidersRequested string
	// HoldHours is releaseAfterHours of the deployment request: the hours the
	// Sovereign stands complete before its parent lets go. Empty: the request
	// asked for none, or nobody said. Check SOV-G02 holds the record against it.
	HoldHours string
	// The wipe that this fire follows: the deployment that was wiped, and the
	// number of its resources that a listing of the cloud account still found
	// after the wipe. Both are given, or neither. Checks FND-G13, CLD-G14
	// and CLD-G16 read them.
	PreviousDeploymentID, PreviousWipeOrphans string
	// Preflight is the numbers of the flight checklist, read before the fire:
	// "<UTC time>;<kind>=<used>/<allowed>/<left>,..." (see parsePreflight).
	// The record carries them as provision.preflight; check FND-G13 reads them.
	Preflight string

	// A run in self (runner.go, executeSelf): the digest of the image that the
	// Job runs, the name of the report it writes, the release the Sovereign
	// runs (the report's label catalyst.openova.io/release, none when empty),
	// and how long it waits until every HelmRelease runs the chart version its
	// spec names.
	SuiteImageDigest, ReportName, Release string
	WaitForReleaseMinutes                 int
	// APIPortOutside is what a dial of port 6443 of every control-plane address
	// gave from a machine that is in no list of the firewall:
	// "<address>=<outcome>,..." (see parseAPIPortOutside). Check NET-G02 reads it.
	APIPortOutside string
	// PeerPortsOutside is what a dial of ports 2379 and 12379 of every
	// control-plane address gave from that machine:
	// "<address>:<port>=<outcome>,..." (see parsePeerPortsOutside). Check
	// NET-G01 reads it.
	PeerPortsOutside string
	// ParentCustody is the file that holds the parent's custody report of the
	// deployment (see parseParentCustody). Check SOV-G08 reads it.
	ParentCustody string

	// Part is one, two or empty (the whole run). Partial is the record of part one
	// that part two joins, and PartialSHA256 its seal, the digest of its finished
	// bytes (record_join.go).
	Part, Partial, PartialSHA256 string
	// OwnerMailbox is the file of the gate's own mailbox (owner_signin.go) and
	// OldLogins the folder with the logins the parent had, one *.kubeconfig per
	// region, found by the digest part one sealed (old_login.go). Both are paths,
	// never a value.
	OwnerMailbox, OldLogins string
	// ParentConsole is the address of the parent's console with its path
	// prefix. Part two signs in there as the owner to read the custody report.
	ParentConsole string
	// ChainWait is how long part two waits for the end of the hand-over chain.
	ChainWait time.Duration

	Record     bool
	RecordDir  string
	KeepOnFail bool
	ReadOnly   bool
}
