package runner

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/url"
	"regexp"
	"strconv"
	"strings"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/machines/runresult"
)

// The tasks and modes the arguments may name. This version runs the tasks inventory and
// hardening in node mode and in SSH mode, the tasks facts, enrol, patch and harden in SSH mode, the
// task test in the Job shape of SSH mode, the tasks facts and patch of a Windows Server
// before 2022 in winrm mode (HTTPS remote management), and the task match, which has no
// target and no mode; any other valid task or mode gives outcome Refused. The task harden
// is the task hardening with the remediation of the profile applied before the evaluation.
var (
	tasks = []string{TaskFacts, TaskEnrol, TaskInventory, TaskHardening, TaskHarden, TaskPatch, TaskTest, TaskMatch,
		TaskWorkerCheck, TaskWorkerJoin, TaskWorkerLeave, TaskWorkerForget}
	modes = []string{ModeNode, ModeSSH, ModeWinRM}
)

// Task and mode names.
const (
	TaskFacts     = "facts"
	TaskEnrol     = "enrol"
	TaskInventory = "inventory"
	TaskHardening = "hardening"
	TaskHarden    = "harden"
	TaskPatch     = "patch"
	TaskTest      = "test"
	TaskMatch     = "match"
	// The four tasks of a MachineWorker (worker.go).
	TaskWorkerCheck  = "worker-check"
	TaskWorkerJoin   = "worker-join"
	TaskWorkerLeave  = "worker-leave"
	TaskWorkerForget = "worker-forget"
	ModeNode         = "node"
	ModeSSH          = "ssh"
	ModeWinRM        = "winrm"
)

// Ref names an object as <namespace>/<name>.
type Ref struct {
	Namespace string
	Name      string
}

// String gives <namespace>/<name>.
func (r Ref) String() string { return r.Namespace + "/" + r.Name }

// Evidence says where the run stores its files: an S3 endpoint, its region, the bucket
// and the key prefix <machine namespace>/<machine name>/<run name>/, or _match/<run name>/
// for the task match.
type Evidence struct {
	Endpoint string
	Region   string
	Bucket   string
	Prefix   string
}

// Config is one run, read from the arguments.
type Config struct {
	Task           string
	Mode           string
	Machine        Ref
	Run            Ref
	Address        string
	OSFamily       string
	OSVersion      string
	ProfileID      string
	ContentRelease string
	DisabledRules  []string
	SBOMKeys       []string // match: the bills of materials to match
	DBRepository   string   // match: the OCI repository of the vulnerability database; empty: Trivy's own
	TestProfiles   []string // test: the profiles of the scope, each once
	Ports          []int    // test: the destination ports of the scope, each once
	RequestsPerSec int      // test: the rate limit passed to the tool
	// patch: the classifications of the updates applied, each once; the reboot
	// policy; and the health checks made from the runner after the patch and
	// again after a reboot.
	Classifications []string
	Reboot          string
	HealthChecks    []HealthCheck
	// SSH mode (facts, inventory, hardening, patch) and winrm mode (facts, patch): the
	// address of OpenBao, which signs the run's SSH certificate or keeps the
	// remote-management password; the host keys pinned on the Machine,
	// none at its first facts run; and the fingerprint the inventory knows,
	// nil when it knows none.
	OpenBaoAddress      string
	PinnedHostKeys      []runresult.HostKey
	ExpectedFingerprint *runresult.Fingerprint
	// enrol: the version of the one-time credential the run reads, the one its
	// MachineRun names; the controller destroys that version when the run ends.
	EnrolVersion int64
	// Worker is the plan of a worker task.
	Worker   WorkerPlan
	Evidence Evidence
}

// hostKeyRE is the SHA256 fingerprint of a host key, as ssh-keygen prints it.
var hostKeyRE = regexp.MustCompile(`^SHA256:[A-Za-z0-9+/]{43}$`)

// The profiles of the task test, and the rate limit of --requests-per-second.
const (
	ProfileWebPassive     = "web-passive"
	ProfileNetworkPassive = "network-passive"
	DefaultRequestsPerSec = 10
	MaxRequestsPerSec     = 50
)

var testProfiles = []string{ProfileWebPassive, ProfileNetworkPassive}

// MatchPrefix is the key prefix of the files of the task match of one run.
func MatchPrefix(run string) string { return "_match/" + run + "/" }

// MaxSBOMKeys is the largest number of bills of materials one match task reads.
const MaxSBOMKeys = 1000

var (
	namespaceRE = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?$`)
	nameRE      = regexp.MustCompile(`^[a-z0-9]([-.a-z0-9]{0,251}[a-z0-9])?$`)
	familyRE    = regexp.MustCompile(`^[a-z][a-z0-9]{0,31}$`)
	versionRE   = regexp.MustCompile(`^[0-9]{1,4}(\.[0-9]{1,4}){0,2}$`)
	profileRE   = regexp.MustCompile(`^xccdf_[A-Za-z0-9.-]+_profile_[A-Za-z0-9_.-]+$`)
	ruleRE      = regexp.MustCompile(`^xccdf_[A-Za-z0-9.-]+_rule_[A-Za-z0-9_.-]+$`)
	releaseRE   = regexp.MustCompile(`^[0-9]+\.[0-9]+\.[0-9]+$`)
	repoRE      = regexp.MustCompile(`^[a-z0-9]([-a-z0-9.]*[a-z0-9])?(:[0-9]{1,5})?(/[a-z0-9]([-._a-z0-9]*[a-z0-9])?)+(:[A-Za-z0-9_][-.A-Za-z0-9_]{0,127})?$`)
	bucketRE    = regexp.MustCompile(`^[a-z0-9][a-z0-9.-]{1,61}[a-z0-9]$`)
	regionRE    = regexp.MustCompile(`^[A-Za-z0-9-]{1,64}$`)
)

// ParseArgs reads the arguments of one run. It fails on an unknown flag, on a missing
// required flag and on a value that does not have the form of its flag. The flags
// --profile-id and --content-release are required, and --disabled-rules is allowed,
// only for the task hardening. The task match takes --run, --sbom-keys, the evidence
// flags and, optionally, --db-repository, and none of the flags of a target. The
// task enrol, and no other, takes --enrol-version.
func ParseArgs(args []string) (Config, error) {
	fs := flag.NewFlagSet("machine-runner", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var c Config
	var machine, run, disabled, sboms, profiles, ports, rate, pins, fingerprint, workerPlan string
	var classes, reboot, checks, enrolVersion string
	fs.StringVar(&c.Task, "task", "", "the task: facts, inventory, hardening, patch or test")
	fs.StringVar(&enrolVersion, "enrol-version", "", "enrol: the version of the one-time credential the run reads, 1 or more")
	fs.StringVar(&workerPlan, "worker", "", "the worker tasks: the plan of the join, JSON; it holds no secret")
	fs.StringVar(&classes, "classifications", "", "patch: comma-separated classifications, security, bugfix or all; default security")
	fs.StringVar(&reboot, "reboot", "", "patch: the reboot policy, IfRequired or Never; default IfRequired")
	fs.StringVar(&checks, "health-checks", "", `patch: the health checks, JSON [{"type":"tcp","port":22}, {"type":"http","port":80,"path":"/","expectStatus":200,"timeout":"5m"}]`)
	fs.StringVar(&c.OpenBaoAddress, "openbao-address", "", "SSH and winrm mode: the address of OpenBao, which signs the SSH certificate or keeps the remote-management password")
	fs.StringVar(&pins, "pinned-host-keys", "", `SSH and winrm mode: the pinned host keys or certificate, JSON [{"type":"ssh-ed25519","sha256":"SHA256:..."}]; empty: none pinned`)
	fs.StringVar(&fingerprint, "expected-fingerprint", "", `SSH and winrm mode: the fingerprint the inventory knows, JSON {"firmwareUUID":"..."}; empty: none`)
	fs.StringVar(&c.Mode, "mode", "", "the mode: node, ssh or winrm")
	fs.StringVar(&machine, "machine", "", "the Machine, as <namespace>/<name>")
	fs.StringVar(&run, "run", "", "the MachineRun, as <namespace>/<name>")
	fs.StringVar(&c.Address, "address", "", "the address of the target")
	fs.StringVar(&c.OSFamily, "os-family", "", "the operating-system family of the target")
	fs.StringVar(&c.OSVersion, "os-version", "", "the operating-system version of the target")
	fs.StringVar(&c.ProfileID, "profile-id", "", "hardening: the XCCDF profile identifier")
	fs.StringVar(&c.ContentRelease, "content-release", "", "hardening: the ComplianceAsCode release")
	fs.StringVar(&disabled, "disabled-rules", "", "hardening: comma-separated XCCDF rule identifiers that are not evaluated")
	fs.StringVar(&sboms, "sbom-keys", "", "match: comma-separated object keys <namespace>/<machine>/<run>/sbom.cdx.json")
	fs.StringVar(&c.DBRepository, "db-repository", "", "match: the OCI repository of the vulnerability database")
	fs.StringVar(&profiles, "test-profile", "", "test: comma-separated profiles, web-passive and network-passive")
	fs.StringVar(&ports, "ports", "", "test: comma-separated destination ports of the target")
	fs.StringVar(&rate, "requests-per-second", "", "test: the rate limit of the tool, 1 to 50; default 10")
	fs.StringVar(&c.Evidence.Endpoint, "evidence-endpoint", "", "the S3 endpoint, https://host[:port], or http:// for a host that ends in .svc or .svc.cluster.local")
	fs.StringVar(&c.Evidence.Region, "evidence-region", "", "the region of the S3 endpoint")
	fs.StringVar(&c.Evidence.Bucket, "evidence-bucket", "", "the evidence bucket")
	fs.StringVar(&c.Evidence.Prefix, "evidence-prefix", "", "the key prefix <namespace>/<machine>/<run>/")
	if err := fs.Parse(args); err != nil {
		return Config{}, err
	}
	if fs.NArg() != 0 {
		return Config{}, fmt.Errorf("unexpected argument %q", fs.Arg(0))
	}
	var problems []string
	bad := func(format string, a ...any) { problems = append(problems, fmt.Sprintf(format, a...)) }
	if !contains(tasks, c.Task) {
		bad("--task must be one of %s", strings.Join(tasks, ", "))
	}
	var ok bool
	if c.Task == TaskMatch {
		if c.Mode != "" || machine != "" || c.Address != "" || c.OSFamily != "" || c.OSVersion != "" {
			bad("--mode, --machine, --address, --os-family and --os-version do not belong to the task match")
		}
	} else {
		if !contains(modes, c.Mode) {
			bad("--mode must be one of %s", strings.Join(modes, ", "))
		}
		if c.Machine, ok = parseRef(machine); !ok {
			bad("--machine must be <namespace>/<name>")
		}
	}
	if c.Run, ok = parseRef(run); !ok {
		bad("--run must be <namespace>/<name>")
	}
	if c.Task == TaskMatch {
		if c.SBOMKeys = splitKeys(sboms); len(c.SBOMKeys) == 0 || len(c.SBOMKeys) > MaxSBOMKeys {
			bad("--sbom-keys must name 1 to %d bills of materials", MaxSBOMKeys)
		}
		for _, k := range c.SBOMKeys {
			if _, ok := SBOMMachine(k); !ok {
				bad("--sbom-keys: %q is not <namespace>/<machine>/<run>/%s", k, FileSBOM)
			}
		}
		if c.DBRepository != "" && !ValidRepository(c.DBRepository) {
			bad("--db-repository must be an OCI repository such as registry.example/trivy-db:2")
		}
	} else {
		if c.Address != "" && net.ParseIP(c.Address) == nil {
			bad("--address must be an IP address")
		}
		// The tasks facts and enrol read the operating system, so they may run without one.
		unknownOS := (c.Task == TaskFacts || c.Task == TaskEnrol) && c.OSFamily == "" && c.OSVersion == ""
		if !unknownOS && !familyRE.MatchString(c.OSFamily) {
			bad("--os-family must be a lower-case word")
		}
		if !unknownOS && !versionRE.MatchString(c.OSVersion) {
			bad("--os-version must be a version such as 24.04")
		}
		if sboms != "" || c.DBRepository != "" {
			bad("--sbom-keys and --db-repository belong to the task match")
		}
	}
	if c.Task == TaskHardening || c.Task == TaskHarden {
		if !profileRE.MatchString(c.ProfileID) {
			bad("--profile-id must be an XCCDF profile identifier")
		}
		if !releaseRE.MatchString(c.ContentRelease) {
			bad("--content-release must be a release such as 0.1.82")
		}
		if disabled != "" {
			for _, rule := range strings.Split(disabled, ",") {
				if !ruleRE.MatchString(rule) {
					bad("--disabled-rules: %q is not an XCCDF rule identifier", rule)
				}
				c.DisabledRules = append(c.DisabledRules, rule)
			}
		}
	} else if c.ProfileID != "" || c.ContentRelease != "" || disabled != "" {
		bad("--profile-id, --content-release and --disabled-rules belong to the task hardening and to the task harden")
	}
	if c.Task == TaskTest {
		if c.TestProfiles = splitKeys(profiles); len(c.TestProfiles) == 0 || !eachOnce(c.TestProfiles, testProfiles) {
			bad("--test-profile must name %s, each once", strings.Join(testProfiles, " or "))
		}
		if c.Ports, ok = ParsePorts(ports); !ok {
			bad("--ports must be comma-separated ports from 1 to 65535, each once")
		}
		if c.RequestsPerSec, ok = parseRate(rate); !ok {
			bad("--requests-per-second must be a whole number from 1 to %d", MaxRequestsPerSec)
		}
		if c.Address == "" {
			bad("--address is required for the task test")
		}
	} else if profiles != "" || ports != "" || rate != "" {
		bad("--test-profile, --ports and --requests-per-second belong to the task test")
	}
	if c.Task == TaskPatch {
		parsePatch(&c, classes, reboot, checks, bad)
	} else if classes != "" || reboot != "" || checks != "" {
		bad("--classifications, --reboot and --health-checks belong to the task patch")
	}
	if c.Task == TaskEnrol {
		var err error
		if c.EnrolVersion, err = strconv.ParseInt(enrolVersion, 10, 64); err != nil || c.EnrolVersion < 1 {
			bad("--enrol-version must be a whole number of 1 or more")
		}
	} else if enrolVersion != "" {
		bad("--enrol-version belongs to the task enrol")
	}
	if contains(workerTasks, c.Task) {
		parseWorker(&c, workerPlan, bad)
	} else if workerPlan != "" {
		bad("--worker belongs to the worker tasks")
	}
	if c.Task == TaskFacts || c.Task == TaskEnrol || contains(workerTasks, c.Task) || (c.Mode == ModeSSH && (c.Task == TaskInventory || c.Task == TaskHardening || c.Task == TaskHarden || c.Task == TaskPatch)) ||
		(c.Mode == ModeWinRM && c.Task == TaskPatch) {
		parseFacts(&c, pins, fingerprint, bad)
	} else if c.OpenBaoAddress != "" || pins != "" || fingerprint != "" {
		bad("--openbao-address, --pinned-host-keys and --expected-fingerprint belong to the task facts, to a scan, a patch or a remediation in SSH mode and to a patch in winrm mode")
	}
	if _, err := CheckEndpoint(c.Evidence.Endpoint); err != nil {
		bad("--evidence-endpoint %s", err)
	}
	if !regionRE.MatchString(c.Evidence.Region) {
		bad("--evidence-region must be a region name")
	}
	if !bucketRE.MatchString(c.Evidence.Bucket) {
		bad("--evidence-bucket must be a bucket name")
	}
	want := c.Machine.Namespace + "/" + c.Machine.Name + "/" + c.Run.Name + "/"
	if c.Task == TaskMatch {
		want = MatchPrefix(c.Run.Name)
	}
	if c.Evidence.Prefix != want {
		bad("--evidence-prefix must be %q", want)
	}
	if len(problems) > 0 {
		return Config{}, errors.New(strings.Join(problems, "; "))
	}
	return c, nil
}

// parsePatch reads the flags of the task patch: the classifications default to security
// and all stands alone; the reboot policy defaults to IfRequired.
func parsePatch(c *Config, classes, reboot, checks string, bad func(string, ...any)) {
	c.Classifications = []string{ClassSecurity}
	if classes != "" {
		c.Classifications = splitKeys(classes)
		if len(c.Classifications) == 0 || !eachOnce(c.Classifications, classifications) ||
			(contains(c.Classifications, ClassAll) && len(c.Classifications) > 1) {
			bad("--classifications must name security and bugfix, each once, or all alone")
		}
	}
	c.Reboot = RebootIfRequired
	if reboot != "" {
		if c.Reboot = reboot; !contains(rebootPolicies, reboot) {
			bad("--reboot must be one of %s", strings.Join(rebootPolicies, ", "))
		}
	}
	var err error
	if c.HealthChecks, err = ParseHealthChecks(checks); err != nil {
		bad("--health-checks %s", err)
	}
}

// parseFacts reads the flags of an SSH session: those of the task facts and of a
// scan in SSH mode. In SSH mode the run needs the target's address and OpenBao's;
// a pin is a key type and a SHA256 fingerprint, and the expected fingerprint a
// JSON object of the fields of a Machine's fingerprint. A scan with no pin is
// refused when it runs, before any certificate is signed. Winrm mode needs the
// same two addresses: the target's and that of OpenBao, which holds its password.
func parseFacts(c *Config, pins, fingerprint string, bad func(string, ...any)) {
	if c.Mode == ModeSSH || c.Mode == ModeWinRM {
		if c.Address == "" {
			bad("--address is required for the task %s in %s mode", c.Task, c.Mode)
		}
		if _, err := CheckEndpoint(c.OpenBaoAddress); err != nil {
			bad("--openbao-address %s", err)
		}
	}
	if pins != "" {
		dec := json.NewDecoder(strings.NewReader(pins))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&c.PinnedHostKeys); err != nil {
			bad("--pinned-host-keys must be a JSON list of {type, sha256}")
		}
		for _, k := range c.PinnedHostKeys {
			if k.Type == "" || !hostKeyRE.MatchString(k.SHA256) {
				bad("--pinned-host-keys: %q is not a key type and a SHA256 fingerprint", k.Type+" "+k.SHA256)
			}
		}
	}
	if fingerprint != "" {
		var fp runresult.Fingerprint
		dec := json.NewDecoder(strings.NewReader(fingerprint))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&fp); err != nil {
			bad("--expected-fingerprint must be a JSON object of firmwareUUID, instanceUUID, serial and machineID")
		} else {
			c.ExpectedFingerprint = &fp
		}
	}
}

// ValidRepository reports whether s has the form of the OCI repository of
// --db-repository, such as registry.example/trivy-db:2.
func ValidRepository(s string) bool { return repoRE.MatchString(s) }

// splitKeys reads a comma-separated list; an empty text gives none.
func splitKeys(s string) []string {
	if s == "" {
		return nil
	}
	return strings.Split(s, ",")
}

// SBOMMachine returns the Machine, <namespace>/<name>, of the object key of a bill of
// materials, <namespace>/<machine>/<run>/sbom.cdx.json.
func SBOMMachine(key string) (string, bool) {
	parts := strings.Split(key, "/")
	if len(parts) != 4 || parts[3] != FileSBOM || !nameRE.MatchString(parts[2]) {
		return "", false
	}
	ref, ok := parseRef(parts[0] + "/" + parts[1])
	return ref.String(), ok
}

// parseRef reads <namespace>/<name>.
func parseRef(s string) (Ref, bool) {
	ns, name, found := strings.Cut(s, "/")
	if !found || !namespaceRE.MatchString(ns) || !nameRE.MatchString(name) {
		return Ref{}, false
	}
	return Ref{Namespace: ns, Name: name}, true
}

// CheckEndpoint accepts https://host[:port], and http://host[:port] only for a host
// whose traffic stays inside the cluster's network (a name that ends in .svc or
// .svc.cluster.local), with no path, query or user part. secure says whether the
// endpoint uses TLS.
func CheckEndpoint(s string) (secure bool, err error) {
	u, err := url.Parse(s)
	switch {
	case err != nil || u.Host == "":
		return false, errors.New("must be https://host[:port]")
	case u.User != nil || (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "":
		return false, errors.New("must be https://host[:port] with nothing after the port")
	case u.Scheme == "https":
		return true, nil
	case u.Scheme == "http" && inCluster(u.Hostname()):
		return false, nil
	}
	return false, errors.New("must use https; http only for a host that ends in .svc or .svc.cluster.local")
}

// inCluster is true for a service name of the cluster: <name>.svc or <name>.svc.cluster.local.
func inCluster(host string) bool {
	for _, suffix := range []string{".svc", ".svc.cluster.local"} {
		if name, ok := strings.CutSuffix(host, suffix); ok && name != "" && !strings.HasSuffix(name, ".") {
			return true
		}
	}
	return false
}

func contains(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}
