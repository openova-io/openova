package runner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"golang.org/x/crypto/ssh"
	"sigs.k8s.io/yaml"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/machines/runresult"
)

// The label and the taint a joined machine carries. The kubelet sets both when
// it registers the Node; the operations controller sets them again when they
// are missing. No workload runs on the Node that does not tolerate the taint.
const (
	WorkerLabel      = "machines.openova.io/joined"
	WorkerTaintValue = "true"
)

// The least a machine needs to be a worker: processors, memory and free room
// under /var/lib. The memory is what the kernel reports of a machine sold with
// 4 GiB.
const (
	workerMinCPUs      = 2
	workerMinMemoryMiB = 3500
	workerMinDiskMiB   = 30 << 10
)

// The reasons a machine does not fit, in the result document and in the Ready
// condition of the MachineWorker.
const (
	ReasonSystem       = "SystemNotSupported"
	ReasonArchitecture = "ArchitectureNotSupported"
	ReasonTools        = "ToolsMissing"
	ReasonRoom         = "RoomTooSmall"
	ReasonOtherCluster = "BelongsToAnotherCluster"
	ReasonNoWay        = "ClusterNotReached"
	ReasonNoRegistry   = "RegistryNotReached"
	ReasonNoRelease    = "ReleaseNotReached"
	ReasonJoinSecret   = "JoinSecretNotAccepted" //nolint:gosec // G101: a reason code, not a credential
)

// workerSystems are the operating systems a worker runs, the ones the platform's
// own nodes and its hardening content are made for.
var workerSystems = map[string][]string{"ubuntu": {"22.04", "24.04"}}

// workerArchitectures are the architectures the platform publishes its images
// for: what uname -m says, and the name Kubernetes and K3s give it.
var workerArchitectures = map[string]string{"x86_64": "amd64", "aarch64": "arm64"}

// WorkerPlan is what the operations controller says about one join. Nothing of
// it is secret: the join secret is read by the run itself, by its version.
type WorkerPlan struct {
	// UID is the MachineWorker's. The machine keeps it in workerClaim, so a
	// second run finishes its own join, and no run touches the cluster files of
	// another cluster or of another MachineWorker.
	UID string `json:"uid"`
	// Node is the name of the Kubernetes Node.
	Node string `json:"node"`
	// Servers are the addresses the API server of the cluster answers on.
	Servers []string `json:"servers,omitempty"`
	// K3sVersion is the version the cluster's control plane runs.
	K3sVersion string `json:"k3sVersion,omitempty"`
	// Encryption is how the cluster encrypts the traffic between its nodes.
	Encryption string `json:"encryption,omitempty"`
	// RegistryHost and Registries are the registry of the Sovereign and the node
	// file /etc/rancher/k3s/registries.yaml of every node.
	RegistryHost string `json:"registryHost,omitempty"`
	Registries   []byte `json:"registries,omitempty"`
	// NodeArtifacts is the path of the node artifacts in that registry; the
	// installer of K3s is one of them (installer).
	NodeArtifacts string `json:"nodeArtifacts,omitempty"`
	// SecretVersion is the version of the entry WorkerSecret names (worker-join).
	SecretVersion int64 `json:"secretVersion,omitempty"`
}

var (
	workerTasks = []string{TaskWorkerCheck, TaskWorkerJoin, TaskWorkerLeave, TaskWorkerForget}
	uidRE       = regexp.MustCompile(`^[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}$`)
	k3sRE       = regexp.MustCompile(`^v[0-9]{1,3}\.[0-9]{1,3}\.[0-9]{1,3}\+k3s[0-9]{1,3}$`)
	hostRE      = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*(:[0-9]{1,5})?$`)
	pathRE      = regexp.MustCompile(`^[a-z0-9]([-._a-z0-9]*[a-z0-9])?(/[a-z0-9]([-._a-z0-9]*[a-z0-9])?)*$`)
	// joinSecretRE is a bootstrap token behind the hash of the cluster's CA. A
	// token of any other form, the lasting token of the cluster's own agents
	// among them, is never written to a machine.
	joinSecretRE = regexp.MustCompile(`^K10[0-9a-f]{64}::[a-z0-9]{6}\.[a-z0-9]{16}$`)
)

// ValidK3sVersion reports whether s is a version of K3s, such as v1.35.10+k3s1.
func ValidK3sVersion(s string) bool { return k3sRE.MatchString(s) }

// WorkerSecret is the entry of the key-value store of OpenBao that holds the
// join secret of one machine, in the subtree the run's own service account
// reads, beside the enrolment credential.
func WorkerSecret(m Ref) string {
	return strings.TrimSuffix(EnrolSecret(m), "/e1") + "/j1"
}

// parseWorker reads --worker, the plan of the worker tasks.
func parseWorker(c *Config, plan string, bad func(string, ...any)) {
	dec := json.NewDecoder(strings.NewReader(plan))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&c.Worker); err != nil {
		bad("--worker must be the JSON object of a worker plan")
		return
	}
	p := c.Worker
	if c.Mode != ModeSSH {
		bad("the task %s runs in SSH mode", c.Task)
	}
	if !uidRE.MatchString(p.UID) {
		bad("--worker: uid must be the UID of the MachineWorker")
	}
	if len(p.Node) > 63 || !nameRE.MatchString(p.Node) {
		bad("--worker: node must be the name of a Node")
	}
	if c.Task == TaskWorkerLeave || c.Task == TaskWorkerForget {
		return
	}
	if len(p.Servers) == 0 || len(p.Servers) > 9 {
		bad("--worker: servers must name 1 to 9 addresses")
	}
	for _, s := range p.Servers {
		host, port, err := net.SplitHostPort(s)
		n, perr := strconv.Atoi(port)
		if err != nil || perr != nil || n < 1 || n > 65535 || net.ParseIP(host) == nil {
			bad("--worker: %q is not <IP>:<port>", s)
		}
	}
	if !k3sRE.MatchString(p.K3sVersion) {
		bad("--worker: k3sVersion must be a version such as v1.35.10+k3s1")
	}
	if encryptionModules[p.Encryption] == nil {
		bad("--worker: encryption must be wireguard or ipsec")
	}
	if !hostRE.MatchString(p.RegistryHost) {
		bad("--worker: registryHost must be a host")
	}
	if !pathRE.MatchString(p.NodeArtifacts) {
		bad("--worker: nodeArtifacts must be a path in the registry")
	}
	if len(p.Registries) == 0 {
		bad("--worker: registries is empty")
	}
	if c.Task == TaskWorkerJoin && p.SecretVersion < 1 {
		bad("--worker: secretVersion must be 1 or more")
	}
}

// The files of a joined machine. workerClaim names the MachineWorker the
// machine belongs to; it is the first file a join writes and the last one a
// removal takes away.
const (
	workerClaim    = "/etc/catalyst-worker"
	workerK3sDir   = "/etc/rancher/k3s"
	workerSecret   = workerK3sDir + "/join"
	workerInstall  = workerK3sDir + "/install.sh"
	workerSysctl   = "/etc/sysctl.d/99-catalyst-inotify.conf"
	workerBinDir   = "/usr/local/bin"
	workerUnit     = "/etc/systemd/system/k3s-agent.service"
	releaseAddress = "https://github.com/k3s-io/k3s/releases/download/"
)

// workerTraces are what K3s, a kubelet and the cluster network leave on a disk.
// A machine that has one of them and no claim is, or was, a node of another
// cluster; a machine that left has none.
var workerTraces = []string{
	workerK3sDir, "/etc/kubernetes", "/var/lib/rancher/k3s", "/var/lib/kubelet", "/var/lib/cilium", "/run/k3s",
	workerBinDir + "/k3s", workerBinDir + "/k3s-killall.sh", workerBinDir + "/k3s-uninstall.sh", workerBinDir + "/k3s-agent-uninstall.sh",
	workerUnit, workerUnit + ".env", "/etc/systemd/system/k3s.service",
	"/etc/cni/net.d/05-cilium.conflist", "/opt/cni/bin/cilium-cni", "/var/log/pods", "/var/log/containers",
}

// workerSysctls are the kernel settings every node of the platform has.
const workerSysctls = "fs.inotify.max_user_instances=8192\nfs.inotify.max_user_watches=1048576\nfs.inotify.max_queued_events=16384\n"

// worker runs one of the four worker tasks over SSH as catalyst-ops, on a
// machine whose host key is pinned and whose fingerprint is the inventory's:
//
//	worker-check   reads the machine and says whether it fits; it changes nothing
//	worker-join    checks again, reads the join secret, installs the K3s agent
//	worker-leave   takes everything of the cluster off the machine
//	worker-forget  takes the login of the platform off the machine
//
// Every step may run twice: a run that was broken off is finished by the next.
func worker(ctx context.Context, cfg Config, env Env) taskResult {
	if len(cfg.PinnedHostKeys) == 0 {
		return refused("the machine has no pinned host key: enrol it first")
	}
	signer, _, err := certificate(ctx, cfg, env)
	if err != nil {
		return notSigned(ctx, err)
	}
	client, t := dial(ctx, cfg, env, signer, &hostKeyCheck{pins: cfg.PinnedHostKeys})
	if t != nil {
		return *t
	}
	defer func() { _ = client.Close() }()
	fp, _ := readFacts(ctx, sshCommander{client})
	if ctx.Err() != nil {
		return taskResult{outcome: runresult.Cancelled, message: "cancelled while the facts were read"}
	}
	if FingerprintMismatch(cfg.ExpectedFingerprint, fp) {
		return taskResult{outcome: runresult.IdentityMismatch, message: "the machine at " + cfg.Address +
			" reports another fingerprint than the one the inventory knows"}
	}
	m := rootShell{ctx: ctx, c: client}
	var r taskResult
	switch cfg.Task {
	case TaskWorkerCheck:
		facts, t := checkWorker(m, cfg.Worker)
		if t != nil {
			return *t
		}
		r = workerDone(env, cfg.Task, "the machine fits", facts)
	case TaskWorkerJoin:
		r = joinWorker(ctx, m, cfg, env)
	case TaskWorkerLeave:
		r = leaveWorker(m, cfg, env)
	default:
		r = forgetWorker(m, cfg, env)
	}
	if ctx.Err() != nil {
		return taskResult{outcome: runresult.Cancelled, message: "cancelled while the task " + cfg.Task + " ran"}
	}
	return r
}

// workerDone writes the completion marker and gives the result of a task that
// did what it is for.
func workerDone(env Env, task, message string, facts *runresult.Worker) taskResult {
	if err := writeMarker(env, task); err != nil {
		return failed("the completion marker was not written: %v", err)
	}
	return taskResult{outcome: runresult.Succeeded, message: message, worker: facts}
}

// notFit is the result of a machine that does not fit.
func notFit(facts *runresult.Worker, reason, format string, a ...any) *taskResult {
	facts.Reason = reason
	return &taskResult{outcome: runresult.Refused, message: fmt.Sprintf(format, a...), worker: facts}
}

// rootShell runs one command as root on the machine, in a session of its own.
// What a command must not show stands on its standard input, never on its line.
type rootShell struct {
	ctx context.Context
	c   *ssh.Client
	// secret is the part of the join secret that no message may show.
	secret string
}

// said is the end of what a failed command wrote, without the secret. The secret
// goes before the text is cut: a cut through it would leave a part standing.
func (m rootShell) said(c capped) string {
	s := c.String()
	if m.secret != "" {
		if len(c.b) == maxOutput {
			s = strings.ToValidUTF8(s[:len(s)-min(len(s), len(m.secret))], "")
		}
		s = strings.ReplaceAll(s, m.secret, "[redacted]")
	}
	s = strings.TrimSpace(s)
	return strings.ToValidUTF8(s[max(0, len(s)-512):], "")
}

func (m rootShell) run(command, stdin string) (string, error) {
	sess, err := m.c.NewSession()
	if err != nil {
		return "", err
	}
	defer func() { _ = sess.Close() }()
	var stdout, stderr capped
	sess.Stdin, sess.Stdout, sess.Stderr = strings.NewReader(stdin), &stdout, &stderr
	done := make(chan error, 1)
	go func() { done <- sess.Run("sudo -n sh -c " + shellWord(command)) }()
	select {
	case <-m.ctx.Done():
		return "", m.ctx.Err()
	case err := <-done:
		if err != nil {
			return "", fmt.Errorf("%w: %s", err, m.said(stderr))
		}
		return strings.TrimSpace(stdout.String()), nil
	}
}

// steps runs named commands in order and stops at the first that fails.
func (m rootShell) steps(list []workerStep) *taskResult {
	for _, s := range list {
		if _, err := m.run(s.command, s.stdin); err != nil {
			t := failed("the step %q failed: %v", s.name, err)
			return &t
		}
	}
	return nil
}

type workerStep struct{ name, command, stdin string }

// write is the step that writes one file whole: a reader never sees half of it.
func write(name, path, mode, content string) workerStep {
	return workerStep{name: name, stdin: content,
		command: "umask 077 && cat > " + path + ".new && chmod " + mode + " " + path + ".new && mv " + path + ".new " + path}
}

// workerState reads whose worker the machine is: its claim, and what a cluster
// left on it.
func workerState(m rootShell) (claim string, traces []string, err error) {
	if claim, err = m.run("cat "+workerClaim+" 2>/dev/null || true", ""); err != nil {
		return "", nil, err
	}
	out, err := m.run("ls -d "+strings.Join(workerTraces, " ")+" 2>/dev/null || true", "")
	if err != nil {
		return "", nil, err
	}
	return claim, strings.Fields(out), nil
}

// checkWorker reads whether the machine fits the plan. It writes nothing. A
// value that cannot be read is a failed check, never a machine that fits.
func checkWorker(m rootShell, p WorkerPlan) (*runresult.Worker, *taskResult) {
	facts := &runresult.Worker{}
	unread := func(what string, err error) (*runresult.Worker, *taskResult) {
		t := failed("%s was not read: %v", what, err)
		return nil, &t
	}
	release, err := m.run("cat /etc/os-release", "")
	if err != nil {
		return unread("the operating system", err)
	}
	id, version := osRelease(release)
	facts.System = strings.TrimSpace(id + " " + version)
	if !slices.Contains(workerSystems[id], version) {
		return nil, notFit(facts, ReasonSystem, "the machine runs %q; a worker runs Ubuntu 22.04 or 24.04", facts.System)
	}
	machine, err := m.run("uname -m", "")
	if err != nil {
		return unread("the architecture", err)
	}
	if facts.Architecture = workerArchitectures[machine]; facts.Architecture == "" {
		facts.Architecture = machine
		return nil, notFit(facts, ReasonArchitecture, "the machine has the architecture %q; the platform has images for x86_64 and aarch64", machine)
	}
	missing, err := m.run("test -d /run/systemd/system || echo systemd; test -f /sys/fs/cgroup/cgroup.controllers || echo cgroup-v2; "+
		"for t in curl ip modprobe sha256sum; do command -v $t >/dev/null || echo $t; done", "")
	if err != nil {
		return unread("the machine's tools", err)
	}
	if missing != "" {
		return nil, notFit(facts, ReasonTools, "the machine has no %s", strings.Join(strings.Fields(missing), ", no "))
	}
	if t := checkEncryption(m, p.Encryption, facts); t != nil {
		return nil, t
	}
	for _, v := range []struct {
		what, command string
		to            *int64
	}{
		{"the number of processors", "nproc", &facts.CPUs},
		{"the memory", "awk '/^MemTotal:/ {print int($2/1024)}' /proc/meminfo", &facts.MemoryMiB},
		{"the free room under /var/lib", "df -Pk /var/lib | awk 'NR==2 {print int($4/1024)}'", &facts.DiskMiB},
	} {
		out, err := m.run(v.command, "")
		if err == nil {
			*v.to, err = strconv.ParseInt(out, 10, 64)
		}
		if err != nil {
			return unread(v.what, err)
		}
	}
	if facts.CPUs < workerMinCPUs || facts.MemoryMiB < workerMinMemoryMiB || facts.DiskMiB < workerMinDiskMiB {
		return nil, notFit(facts, ReasonRoom, "the machine has %d processors, %d MiB of memory and %d MiB free under /var/lib; a worker needs %d, %d and %d",
			facts.CPUs, facts.MemoryMiB, facts.DiskMiB, workerMinCPUs, workerMinMemoryMiB, workerMinDiskMiB)
	}
	if facts.MachineID, err = m.run("cat /etc/machine-id", ""); err != nil {
		return unread("the machine ID", err)
	}
	if facts.MachineID == "" {
		return unread("the machine ID", errors.New("/etc/machine-id is empty"))
	}
	claim, traces, err := workerState(m)
	if err != nil {
		return unread("the state of the machine", err)
	}
	if (claim != "" && claim != p.UID) || (claim == "" && len(traces) > 0) {
		return nil, notFit(facts, ReasonOtherCluster, "the machine is, or was, a node of another cluster (it has %s); take that off it first",
			append(traces, workerClaim)[0])
	}
	return reachWorker(m, p, facts)
}

// reachWorker reads the machine's way to the cluster, to the Sovereign's
// registry and to the release of K3s every node installs from.
func reachWorker(m rootShell, p WorkerPlan, facts *runresult.Worker) (*runresult.Worker, *taskResult) {
	// The certificate is not checked here: this reads whether an address answers.
	// The agent checks the cluster's CA against the hash in its join secret.
	code := func(flags, address string) string {
		out, err := m.run("curl -sS -o /dev/null -m 20 -w '%{http_code}' "+flags+" "+shellWord(address)+" 2>/dev/null || true", "")
		if err != nil {
			return ""
		}
		return out
	}
	for _, s := range p.Servers {
		if code("-k", "https://"+s+"/cacerts") == "200" {
			facts.Server = s
			break
		}
	}
	if facts.Server == "" {
		return nil, notFit(facts, ReasonNoWay, "the machine does not reach the cluster at %s", strings.Join(p.Servers, ", "))
	}
	if c := code("", "https://"+p.RegistryHost+"/v2/"); c != "200" && c != "401" {
		return nil, notFit(facts, ReasonNoRegistry, "the machine does not reach the Sovereign's registry %s", p.RegistryHost)
	}
	if code("-L", releaseAddress+url.PathEscape(p.K3sVersion)+"/sha256sum-"+facts.Architecture+".txt") != "200" {
		return nil, notFit(facts, ReasonNoRelease, "the machine does not reach the release %s of K3s, which every node installs from", p.K3sVersion)
	}
	if _, err := m.run(installer(p), ""); err != nil {
		return nil, notFit(facts, ReasonNoRelease, "the machine does not read the installer of K3s %s in the Sovereign's registry %s", p.K3sVersion, p.RegistryHost)
	}
	return facts, nil
}

// installer is the command that reads the installer of K3s in the Sovereign's
// own registry, as a node of a pool does at its first boot: with the anonymous
// pull token when the registry asks for one. It leaves the address in $u, the
// SHA-256 of the one layer in $d and the options of curl in get, writes nothing
// and ends with an error when there is no such artifact.
func installer(p WorkerPlan) string {
	repository := p.NodeArtifacts + "/k3s-install"
	return "u=" + shellWord("https://"+p.RegistryHost+"/v2/"+repository) + " r=" + shellWord(repository) +
		" t=" + shellWord(strings.ReplaceAll(p.K3sVersion, "+", "-")) + `
a=$(curl -sS -m 30 -I "$u/manifests/$t" | sed -n 's/.*realm="\([^"]*\)",service="\([^"]*\)".*/\1?service=\2/p')
k=
if test -n "$a"; then k=$(curl -fsS -m 30 "$a&scope=repository:$r:pull" | sed -n 's/.*"token": *"\([^"]*\).*/\1/p'); fi
get() { curl -fsSL -m 120 ${k:+-H} ${k:+"Authorization: Bearer $k"} "$@"; }
d=$(get -H 'Accept: application/vnd.oci.image.manifest.v1+json' "$u/manifests/$t" | grep -o 'sha256:[0-9a-f]*' | tail -n 1 | cut -c8-)
test -n "$d"`
}

// joinWorker checks the machine again and makes it an agent of the cluster. The
// join secret reaches the machine on the standard input of one command, into a
// file only root reads, and stands in no message.
func joinWorker(ctx context.Context, m rootShell, cfg Config, env Env) taskResult {
	facts, t := checkWorker(m, cfg.Worker)
	if t != nil {
		return *t
	}
	secret, err := readJoinSecret(ctx, cfg, env)
	if err != nil {
		return taskResult{outcome: runresult.AuthFailed, message: "the join secret was not read: " + err.Error()}
	}
	if !joinSecretRE.MatchString(secret) {
		return *notFit(facts, ReasonJoinSecret, "the join secret is not a bootstrap token behind the hash of the cluster's CA; nothing was changed on the machine")
	}
	_, m.secret, _ = strings.Cut(secret, ".")
	settings, err := workerSettings(cfg.Worker, facts.Server)
	if err != nil {
		return failed("the settings of the agent were not made: %v", err)
	}
	uid := shellWord(cfg.Worker.UID)
	if t := m.steps([]workerStep{
		{name: "Claim the machine", command: "(set -C; printf '%s\\n' " + uid + " > " + workerClaim + ") 2>/dev/null; test \"$(cat " + workerClaim + ")\" = " + uid},
		{name: "Make the folder of K3s", command: "mkdir -p " + workerK3sDir + " && chmod 0755 " + workerK3sDir},
		write("Write the kernel settings of every node", workerSysctl, "0644", workerSysctls),
		{name: "Apply the kernel settings", command: "sysctl -q -p " + workerSysctl},
		write("Write the registry settings of every node", workerK3sDir+"/registries.yaml", "0644", string(cfg.Worker.Registries)),
		write("Write the settings of the agent", workerK3sDir+"/config.yaml", "0600", settings),
		write("Write the join secret", workerSecret, "0600", secret+"\n"),
		{name: "Fetch the installer of the release", command: installer(cfg.Worker) + " && get -o " + workerInstall +
			" \"$u/blobs/sha256:$d\" && echo \"$d  " + workerInstall + "\" | sha256sum -c - >/dev/null"},
		// The installer fetches the binary and compares it with the checksum of its release.
		{name: "Install and start the agent", command: "INSTALL_K3S_VERSION=" + shellWord(cfg.Worker.K3sVersion) +
			" INSTALL_K3S_FORCE_RESTART=true INSTALL_K3S_EXEC=agent sh " + workerInstall},
	}); t != nil {
		return *t
	}
	// An agent that runs is not a node yet: the controller reads the Node.
	if _, err := m.run("systemctl is-active --quiet k3s-agent", ""); err != nil {
		return failed("the K3s agent does not run: %v", err)
	}
	return workerDone(env, cfg.Task, "the K3s agent "+cfg.Worker.K3sVersion+" runs and asks "+facts.Server+" to join", facts)
}

// readJoinSecret reads the one version of the machine's join secret the plan names.
func readJoinSecret(ctx context.Context, cfg Config, env Env) (string, error) {
	hc := env.storeClient()
	token, err := baoLoginAt(ctx, cfg, env, hc, OpenBaoReadRole)
	if err != nil {
		return "", err
	}
	var kv struct {
		Data struct {
			Data map[string]string `json:"data"`
		} `json:"data"`
	}
	path := "/v1/mounted/data/" + WorkerSecret(cfg.Machine) + "?version=" + strconv.FormatInt(cfg.Worker.SecretVersion, 10)
	if _, err := baoRequest(ctx, hc, http.MethodGet, cfg.OpenBaoAddress, path, token, nil, &kv); err != nil {
		return "", err
	}
	return kv.Data.Data["token"], nil
}

// workerSettings is /etc/rancher/k3s/config.yaml of the agent: the settings the
// platform's own workers get on their command line, and the taint and the label
// of a joined machine. The architecture is a label the kubelet sets by itself
// (kubernetes.io/arch).
func workerSettings(p WorkerPlan, server string) (string, error) {
	args := []string{"image-gc-high-threshold=70", "image-gc-low-threshold=60", "minimum-image-ttl-duration=2h"}
	minor, err := strconv.Atoi(strings.Split(p.K3sVersion, ".")[1])
	if err != nil {
		return "", err
	}
	if minor >= 35 {
		args = append(args, "feature-gates=ClusterTrustBundle=true,ClusterTrustBundleProjection=true,PodCertificateRequest=true")
	}
	out, err := yaml.Marshal(map[string]any{
		"server":                            "https://" + server,
		"token-file":                        workerSecret,
		"node-name":                         p.Node,
		"node-label":                        []string{WorkerLabel + "=" + p.Node},
		"node-taint":                        []string{WorkerLabel + "=" + WorkerTaintValue + ":NoSchedule"},
		"disable-default-registry-endpoint": true,
		"kubelet-arg":                       args,
	})
	return string(out), err
}

// workerMounts are the folders of an agent below which volumes are mounted.
const workerMounts = "/var/lib/kubelet /var/lib/rancher/k3s /run/k3s"

// leaveWorker takes everything of the cluster off the machine and reads that
// nothing of it is left; the claim goes last, so a run that was broken off is
// finished by the next.
func leaveWorker(m rootShell, cfg Config, env Env) taskResult {
	claim, traces, err := workerState(m)
	switch {
	case err != nil:
		return failed("the state of the machine was not read: %v", err)
	case claim == "" && len(traces) == 0:
		return workerDone(env, cfg.Task, "the machine has nothing of the cluster", nil)
	case claim != cfg.Worker.UID:
		return *notFit(&runresult.Worker{}, ReasonOtherCluster, "the machine does not belong to this worker; nothing was changed on it")
	}
	if t := m.steps([]workerStep{
		// Disabled, the agent does not mount again after a restart of the machine.
		{name: "Stop the agent", command: "systemctl disable --now k3s-agent 2>/dev/null || true; " +
			"if systemctl is-active k3s-agent >/dev/null 2>&1; then echo \"the agent still runs\" >&2; exit 1; fi"},
		// The killall script of K3s removes each path that it unmounted, with all that
		// is then in it. When a later mount lies over an earlier one, at the same path
		// or above it, that is the volume of the earlier one. /proc/mounts names them
		// in the order they were made.
		{name: "See that no volume is mounted over another", command: "test -r /proc/mounts || exit 1; for d in " + workerMounts + "; do " +
			"test -e $d || continue; p=$(readlink -f $d) && m=$(awk -v p=\"$p/\" 'index($2 \"/\", p) == 1 {" +
			"for (s in seen) if (index(s \"/\", $2 \"/\") == 1) {print $2; exit} seen[$2]}' /proc/mounts) || exit 1; " +
			"if test -n \"$m\"; then echo \"a volume is mounted over another one at $m; restart the machine\" >&2; exit 1; fi; done"},
		// The killall script stops the containers and unmounts what it can; it removes
		// no path that is still mounted. Its exit code is the one of its last line,
		// about packet filters, so what it did is read by the steps after it.
		{name: "Stop the containers", command: "if test -x " + workerBinDir + "/k3s-killall.sh; then " + workerBinDir + "/k3s-killall.sh >/dev/null 2>&1 || true; fi; " +
			"if systemctl is-active k3s-agent >/dev/null 2>&1; then echo \"the agent still runs\" >&2; exit 1; fi"},
		// What is still mounted below these folders is a volume, and the uninstaller
		// removes the kubelet's folder with all that is in it. /proc/mounts has the
		// path without symbolic links. A restart of the machine ends the mounts.
		{name: "See that no volume is mounted", command: "test -r /proc/mounts || exit 1; for d in " + workerMounts + "; do " +
			"test -e $d || continue; p=$(readlink -f $d) && m=$(awk -v p=\"$p/\" 'index($2, p) == 1 {print $2; exit}' /proc/mounts) || exit 1; " +
			"if test -n \"$m\"; then echo \"a volume is still mounted at $m; restart the machine\" >&2; exit 1; fi; done"},
		// Cilium mounts the control groups of the machine below its folder, and no
		// script of K3s unmounts them: a file there cannot be removed.
		{name: "Unmount the folder of the cluster network", command: "p=$(readlink -f /run/cilium) && " +
			"l=$(awk -v p=\"$p/\" 'index($2 \"/\", p) == 1 {print $2}' /proc/mounts) || exit 1; " +
			"for m in $(printf '%s\\n' \"$l\" | sort -r); do umount \"$m\" || { echo \"$m is still mounted; restart the machine\" >&2; exit 1; }; done"},
		{name: "Uninstall the agent", command: "if test -x " + workerBinDir + "/k3s-agent-uninstall.sh; then " + workerBinDir + "/k3s-agent-uninstall.sh; fi"},
		{name: "Take the cluster network off", command: "for l in cilium_vxlan cilium_geneve cilium_host cilium_net; do ip link delete $l 2>/dev/null || true; done; rm -rf /sys/fs/bpf/cilium /run/cilium"},
		{name: "Remove the files of the cluster", command: "for l in kubectl crictl ctr; do if test \"$(readlink " + workerBinDir + "/$l)\" = k3s; then rm -f " + workerBinDir + "/$l; fi; done; rm -rf " +
			strings.Join(workerTraces, " ") + " " + workerSysctl + " && systemctl daemon-reload"},
	}); t != nil {
		return *t
	}
	_, traces, err = workerState(m)
	if err != nil {
		return failed("the state of the machine was not read: %v", err)
	}
	if len(traces) > 0 {
		return failed("the machine still has %s", strings.Join(traces, ", "))
	}
	if _, err := m.run("rm -f "+workerClaim, ""); err != nil {
		return failed("the claim was not removed: %v", err)
	}
	return workerDone(env, cfg.Task, "nothing of the cluster is left on the machine", nil)
}

// workerLogin are the files the enrolment wrote (enrolSteps).
var workerLogin = []string{
	"/etc/ssh/sshd_config.d/00-catalyst-ops.conf", "/etc/ssh/auth_principals/catalyst-ops",
	"/etc/ssh/catalyst_user_ca.pub", "/etc/sudoers.d/catalyst-ops",
}

// forgetWorker takes the login of the platform off the machine, in one command:
// first no new session opens, then the account goes with the session that runs it.
func forgetWorker(m rootShell, cfg Config, env Env) taskResult {
	claim, _, err := workerState(m)
	if err != nil {
		return failed("the state of the machine was not read: %v", err)
	}
	if claim != "" {
		return *notFit(&runresult.Worker{}, ReasonOtherCluster, "the machine is still a worker; its login stays until it left")
	}
	if _, err := m.run("rm -f "+strings.Join(workerLogin, " ")+" && { systemctl reload ssh.service 2>/dev/null || systemctl reload sshd.service; } && "+
		"{ ! id -u catalyst-ops >/dev/null 2>&1 || { userdel -f -r catalyst-ops 2>/dev/null; ! id -u catalyst-ops >/dev/null 2>&1; }; }", ""); err != nil {
		return failed("the login of the platform was not taken off: %v", err)
	}
	return workerDone(env, cfg.Task, "the login of the platform is off the machine", nil)
}
