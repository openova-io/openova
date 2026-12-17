// Package trustroot reads the trust root of a running cluster: the etcd encryption of its
// k3s servers, the Secrets that held the Shamir unseal key and the root token of OpenBao,
// and the seal and version of every OpenBao server. Two commands use it:
// cmd/check-live-trust-root, the read-only check of one cluster, and
// cmd/sec-migrate-existing-sovereign, the migration of an existing cluster that ends with
// the same check (docs/RUNBOOKS.md, "Trust-root migration of an existing cluster").
//
// A value that cannot be read is unknown and fails a check: it is never taken as absent.
package trustroot

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"strconv"
	"strings"
)

// Runner runs argv with stdin (nil for none) and writes its standard output to stdout.
// An exit status other than 0 is an error that carries the standard error text.
type Runner func(stdin io.Reader, stdout io.Writer, argv ...string) error

// Exec is the Runner of the operating system. Every argument comes from the sovereign-admin's
// flags and the tool's fixed command lines; secret values are passed on stdin, never in the
// argv of a process it starts. One process on a node takes a secret value as an argument,
// because the product allows no other way: `k3s token rotate --new-token` on the first
// server, which a shell there starts as root with the value it read from stdin. Every local
// user of that server can read that argument in its process list (/proc/<pid>/cmdline), root
// alone where /proc is mounted with hidepid=2, for the seconds the rotation runs.
func Exec(stdin io.Reader, stdout io.Writer, argv ...string) error {
	if len(argv) == 0 {
		return errors.New("no command")
	}
	cmd := exec.Command(argv[0], argv[1:]...) // #nosec G204 -- the sovereign-admin's tools and fixed arguments
	cmd.Stdin = stdin
	cmd.Stdout = stdout
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("%s %s: %w: %s", argv[0], first(argv[1:]), err, strings.TrimSpace(stderr.String()))
	}
	return nil
}

func first(a []string) string {
	if len(a) == 0 {
		return ""
	}
	return a[0]
}

// Kube runs kubectl against one kubeconfig and, when set, one context.
type Kube struct {
	Run        Runner
	Kubectl    string
	Kubeconfig string
	Context    string
}

// Argv is the command line of kubectl with args.
func (k Kube) Argv(args ...string) []string {
	a := []string{k.Kubectl, "--kubeconfig", k.Kubeconfig}
	if k.Context != "" {
		a = append(a, "--context", k.Context)
	}
	return append(a, args...)
}

// Out runs kubectl with args and returns its standard output, also when it fails.
func (k Kube) Out(args ...string) ([]byte, error) {
	var b bytes.Buffer
	err := k.Run(nil, &b, k.Argv(args...)...)
	return b.Bytes(), err
}

// In runs kubectl with args and stdin.
func (k Kube) In(stdin []byte, args ...string) ([]byte, error) {
	var b bytes.Buffer
	err := k.Run(bytes.NewReader(stdin), &b, k.Argv(args...)...)
	return b.Bytes(), err
}

// Node runs a command as root on a node through the sovereign-admin's node-exec command, called
// as <command...> <node name> <argv...>; it passes stdin and stdout through. With Quote,
// argv goes as one shell-quoted word, which is what ssh hands to the node's shell;
// without it the command must keep argv as it is.
type Node struct {
	Run     Runner
	Command []string
	Quote   bool
}

// Out runs argv on node with stdin (nil for none) and returns its standard output.
func (n Node) Out(node string, stdin []byte, argv ...string) ([]byte, error) {
	var b bytes.Buffer
	var in io.Reader
	if stdin != nil {
		in = bytes.NewReader(stdin)
	}
	a := append(append([]string{}, n.Command...), node)
	if n.Quote {
		a = append(a, ShellQuote(argv))
	} else {
		a = append(a, argv...)
	}
	err := n.Run(in, &b, a...)
	return b.Bytes(), err
}

// ShellQuote joins argv into one line that a POSIX shell splits back into argv.
func ShellQuote(argv []string) string {
	q := make([]string, len(argv))
	for i, a := range argv {
		q[i] = "'" + strings.ReplaceAll(a, "'", `'\''`) + "'"
	}
	return strings.Join(q, " ")
}

// NodeFlag reads the -node-exec flag: the command and its leading arguments, split at
// spaces ("ssh -l root"). It returns nil for an empty flag.
func NodeFlag(run Runner, command string, quote bool) *Node {
	f := strings.Fields(command)
	if len(f) == 0 {
		return nil
	}
	return &Node{Run: run, Command: f, Quote: quote}
}

// RemovedSecrets are the Secrets of the namespace of OpenBao that held the Shamir unseal
// key, the root token, the record of the first initialisation and the recovery seed. A
// migrated cluster has none of them.
var RemovedSecrets = []string{"openbao-unseal-keys", "openbao-root-token", "openbao-init-trace", "openbao-recovery-seed"}

// EncryptHashAnnotation is the node annotation in which k3s records, per server, the stage
// of the last rotation of the etcd encryption keys and the hash of the encryption config.
const EncryptHashAnnotation = "etcd.k3s.cattle.io/encrypt-hash"

// ControlPlaneLabel selects the k3s servers.
const ControlPlaneLabel = "node-role.kubernetes.io/control-plane=true"

// NodeInfo is what the checks read of a node.
type NodeInfo struct {
	Name        string
	EncryptHash string
	Ready       bool
	Kubelet     string
}

// ParseNodes reads the output of kubectl get nodes -o json.
func ParseNodes(data []byte) ([]NodeInfo, error) {
	var list struct {
		Items []struct {
			Metadata struct {
				Name        string            `json:"name"`
				Annotations map[string]string `json:"annotations"`
			} `json:"metadata"`
			Status struct {
				Conditions []struct {
					Type   string `json:"type"`
					Status string `json:"status"`
				} `json:"conditions"`
				NodeInfo struct {
					KubeletVersion string `json:"kubeletVersion"`
				} `json:"nodeInfo"`
			} `json:"status"`
		} `json:"items"`
	}
	if err := json.Unmarshal(data, &list); err != nil {
		return nil, fmt.Errorf("node list is not JSON: %w", err)
	}
	var out []NodeInfo
	for _, it := range list.Items {
		n := NodeInfo{Name: it.Metadata.Name, EncryptHash: it.Metadata.Annotations[EncryptHashAnnotation], Kubelet: it.Status.NodeInfo.KubeletVersion}
		for _, c := range it.Status.Conditions {
			if c.Type == "Ready" && c.Status == "True" {
				n.Ready = true
			}
		}
		out = append(out, n)
	}
	return out, nil
}

// Nodes lists the nodes that selector selects.
func Nodes(k Kube, selector string) ([]NodeInfo, error) {
	data, err := k.Out("get", "nodes", "-l", selector, "-o", "json")
	if err != nil {
		return nil, err
	}
	return ParseNodes(data)
}

// CheckEncryptHashes holds that every server finished its last rotation of the etcd
// encryption keys (stage start or reencrypt_finished) under the same encryption config.
// No server, or a server without the annotation, fails: k3s writes the annotation only on
// a server that runs with secrets encryption.
func CheckEncryptHashes(nodes []NodeInfo) error {
	if len(nodes) == 0 {
		return errors.New("no control-plane node was read")
	}
	hash := ""
	for i, n := range nodes {
		stage, h, ok := strings.Cut(n.EncryptHash, "-")
		if !ok || h == "" {
			return fmt.Errorf("node %s has no %s annotation: secrets encryption is not on", n.Name, EncryptHashAnnotation)
		}
		if stage != "start" && stage != "reencrypt_finished" {
			return fmt.Errorf("node %s is at rotation stage %s, not start or reencrypt_finished", n.Name, stage)
		}
		if i > 0 && h != hash {
			return fmt.Errorf("node %s has encryption config hash %s, node %s has %s", n.Name, h, nodes[0].Name, hash)
		}
		hash = h
	}
	return nil
}

// EncryptStatus is the output of k3s secrets-encrypt status on a server.
type EncryptStatus struct {
	Enabled     bool
	Stage       string
	HashesMatch bool
}

// ParseEncryptStatus reads the output of k3s secrets-encrypt status.
func ParseEncryptStatus(text string) (EncryptStatus, error) {
	var s EncryptStatus
	seen := 0
	for _, line := range strings.Split(text, "\n") {
		key, val, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		val = strings.TrimSpace(val)
		switch strings.TrimSpace(key) {
		case "Encryption Status":
			s.Enabled = val == "Enabled"
			seen++
		case "Current Rotation Stage":
			s.Stage = val
			seen++
		case "Server Encryption Hashes":
			s.HashesMatch = val == "All hashes match"
			seen++
		}
	}
	if seen != 3 {
		return s, errors.New("k3s secrets-encrypt status printed no Encryption Status, Current Rotation Stage and Server Encryption Hashes lines")
	}
	return s, nil
}

// Finished holds that encryption is enabled, the last rotation finished and every server
// runs the same encryption config.
func (s EncryptStatus) Finished() error {
	switch {
	case !s.Enabled:
		return errors.New("encryption status is not Enabled")
	case s.Stage != "start" && s.Stage != "reencrypt_finished":
		return fmt.Errorf("current rotation stage is %s, not start or reencrypt_finished", s.Stage)
	case !s.HashesMatch:
		return errors.New("server encryption hashes do not all match")
	}
	return nil
}

// CheckSecretsAbsent holds that none of RemovedSecrets exists in namespace ns.
func CheckSecretsAbsent(k Kube, ns string) error {
	var present []string
	for _, name := range RemovedSecrets {
		out, err := k.Out("-n", ns, "get", "secret", name, "--ignore-not-found", "-o", "name")
		if err != nil {
			return fmt.Errorf("secret %s/%s could not be read, so it is unknown: %w", ns, name, err)
		}
		if strings.TrimSpace(string(out)) != "" {
			present = append(present, name)
		}
	}
	if len(present) > 0 {
		return fmt.Errorf("secrets still present in %s: %s", ns, strings.Join(present, ", "))
	}
	return nil
}

// BaoStatus is the output of bao status -format=json.
type BaoStatus struct {
	Type        string `json:"type"`
	Initialized bool   `json:"initialized"`
	Sealed      bool   `json:"sealed"`
	Version     string `json:"version"`
	Migration   bool   `json:"migration"`
	HAEnabled   bool   `json:"ha_enabled"`
	IsSelf      bool   `json:"is_self"`
}

// ParseBaoStatus reads the output of bao status -format=json. bao exits 2 when the server
// is sealed, so out is read whatever the exit status; only output that is not the status
// is an error, and it carries runErr.
func ParseBaoStatus(out []byte, runErr error) (BaoStatus, error) {
	var s BaoStatus
	if err := json.Unmarshal(bytes.TrimSpace(out), &s); err != nil || s.Version == "" {
		if runErr != nil {
			return s, fmt.Errorf("bao status could not be read: %w", runErr)
		}
		return s, errors.New("bao status printed no status")
	}
	return s, nil
}

// Migrated holds that the server runs OpenBao 2.7, initialised and unsealed by a seal
// that is not Shamir, with no seal migration in progress.
func (s BaoStatus) Migrated() error {
	switch {
	case s.Type == "" || s.Type == "shamir":
		return fmt.Errorf("seal type is %q", s.Type)
	case !s.Initialized:
		return errors.New("not initialised")
	case s.Sealed:
		return errors.New("sealed")
	case s.Migration:
		return errors.New("a seal migration is in progress")
	case !strings.HasPrefix(s.Version, "2.7."):
		return fmt.Errorf("version is %s, not 2.7.x", s.Version)
	}
	return nil
}

// BaoPods names the pods of the OpenBao StatefulSet in namespace ns.
func BaoPods(k Kube, ns string) ([]string, error) {
	out, err := k.Out("-n", ns, "get", "statefulset", "openbao", "-o", "jsonpath={.spec.replicas}")
	if err != nil {
		return nil, err
	}
	n, err := strconv.Atoi(strings.TrimSpace(string(out)))
	if err != nil || n < 1 {
		return nil, fmt.Errorf("statefulset %s/openbao has replicas %q", ns, strings.TrimSpace(string(out)))
	}
	pods := make([]string, n)
	for i := range pods {
		pods[i] = fmt.Sprintf("openbao-%d", i)
	}
	return pods, nil
}

// PodStatus runs bao status in pod.
func PodStatus(k Kube, ns, pod string) (BaoStatus, error) {
	out, err := k.Out("-n", ns, "exec", pod, "-c", "openbao", "--", "bao", "status", "-format=json")
	return ParseBaoStatus(out, err)
}

// Result is the verdict of one check.
type Result struct {
	Name string
	Err  error
}

// Check runs every check of the trust root of the cluster k reaches, OpenBao in namespace
// ns. With node set, it also runs k3s secrets-encrypt status on every server.
func Check(k Kube, ns string, node *Node) []Result {
	var res []Result
	servers, err := Nodes(k, ControlPlaneLabel)
	if err == nil {
		err = CheckEncryptHashes(servers)
	}
	res = append(res, Result{"etcd encryption (node annotations)", err})
	if node != nil {
		for _, s := range servers {
			out, err := node.Out(s.Name, nil, "k3s", "secrets-encrypt", "status")
			var st EncryptStatus
			if err == nil {
				st, err = ParseEncryptStatus(string(out))
			}
			if err == nil {
				err = st.Finished()
			}
			res = append(res, Result{"etcd encryption status on " + s.Name, err})
		}
	}
	res = append(res, Result{"unseal-key and root-token secrets absent", CheckSecretsAbsent(k, ns)})
	pods, err := BaoPods(k, ns)
	if err != nil {
		return append(res, Result{"openbao servers", err})
	}
	for _, p := range pods {
		st, err := PodStatus(k, ns, p)
		if err == nil {
			err = st.Migrated()
		}
		res = append(res, Result{"openbao seal and version on " + p, err})
	}
	return res
}
