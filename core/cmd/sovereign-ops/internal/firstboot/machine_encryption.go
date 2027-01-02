package firstboot

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// The traffic between the machines of a cluster is encrypted in one way, the
// same on every machine of it, because two machines that encrypt in different
// ways cannot talk. Every cloud's nodes use WireGuard, and nothing here runs
// there. A machine its owner gave may have a kernel without WireGuard: then the
// first boot takes IPsec when the kernel has that, and none when it has neither.
// A cluster without either stays one machine: the join of a second one is
// refused (internal/machines of the console's API).
const (
	wireguardMode = "wireguard"
	ipsecMode     = "ipsec"
	noneMode      = "none"

	machineEncryption = "machine-encryption"
	// encryptionFile holds the way the first boot chose. It is chosen once: a
	// kernel update that brings WireGuard later does not change a cluster that
	// runs with IPsec.
	encryptionFile = stateDir + "/node-encryption"
	// xfrmFile is there when the kernel has the framework of IPsec and counts
	// its errors, which the network agent reads.
	xfrmFile = "/proc/net/xfrm_stat"
	// knownModule is one every node needs. Its absence says that the question
	// was not answered, not that the kernel has nothing.
	knownModule = "overlay"

	ipsecKeyFile = "cilium-ipsec-keys"
	highestKeyID = 15 // the packets carry four bits of it
	agentTimeout = "--timeout=10m"
)

// ipsecModules are the kernel's parts of IPsec as the network agent uses it:
// ESP with AES-GCM. internal/machines/runner asks a joining machine for the same.
var ipsecModules = strings.Fields("esp4 xfrm_user xfrm_algo gcm ctr seqiv")

// kernelEncryption tells which way this kernel can encrypt. "No module" counts
// only when modprobe answers at all: a missing or broken modprobe is an error,
// never a machine that cannot encrypt.
func kernelEncryption(ctx context.Context, r Runner, xfrm func() bool) (string, error) {
	has := func(module string) bool {
		_, err := r.Run(ctx, Cmd{Name: "modprobe", Args: []string{"-n", "-q", module}})
		return err == nil
	}
	if has(wireguardMode) {
		return wireguardMode, nil
	}
	mode := ipsecMode
	if !xfrm() || slices.ContainsFunc(ipsecModules, func(module string) bool { return !has(module) }) {
		mode = noneMode
	}
	if !has(knownModule) {
		return "", errors.New("modprobe does not tell which modules the kernel has (it does not know " + knownModule + ", which every node needs), so how this machine can encrypt is not known")
	}
	return mode, nil
}

// checkEncryption tells the owner how the traffic between machines will be
// encrypted.
func (m *machine) checkEncryption(ctx context.Context, f *findings) {
	const c = "node-encryption"
	mode, err := kernelEncryption(ctx, m.r, func() bool { return m.exists(xfrmFile) })
	switch {
	case err != nil:
		f.add(c, findingRefused, "", err.Error(), "make modprobe work and install the package with the kernel's further modules")
	case mode == ipsecMode:
		f.add(c, findingStated, mode, "this kernel has no WireGuard, so the traffic between machines is encrypted with IPsec; the network between the machines must let the IP protocol 50 (ESP) pass", "")
	case mode == noneMode:
		f.add(c, findingStated, mode, "this kernel has neither WireGuard nor IPsec, so it cannot encrypt the traffic between machines; one machine has none, and a second machine is refused while this is so", turnOnRepair)
	default:
		f.add(c, findingOK, mode, "", "")
	}
}

const turnOnRepair = "install the package with the kernel's further modules, or start the machine with a kernel that has WireGuard or IPsec, then run firstboot " + machineEncryption + " --turn-on"

// nodeEncryption is how this node's cluster encrypts. Only a machine its owner
// gave has a choice; on every other node the agent gets WireGuard, and a kernel
// without it fails there as before.
func (b *boot) nodeEncryption(ctx context.Context) (string, error) {
	given, err := b.givenMachine()
	if err != nil || !given {
		return wireguardMode, err
	}
	data, err := os.ReadFile(b.path(encryptionFile))
	if err == nil {
		mode := strings.TrimSpace(string(data))
		if !slices.Contains([]string{wireguardMode, ipsecMode, noneMode}, mode) {
			return "", fmt.Errorf("the file %s holds none of the ways to encrypt", encryptionFile)
		}
		return mode, nil
	}
	if !errors.Is(err, fs.ErrNotExist) {
		return "", err
	}
	mode, err := kernelEncryption(ctx, b.r, func() bool {
		_, err := os.Stat(b.path(xfrmFile))
		return err == nil
	})
	if err != nil {
		return "", err
	}
	b.logf("[cilium] traffic between the machines of this cluster: %s", mode)
	return mode, b.keepEncryption(mode)
}

func (b *boot) keepEncryption(mode string) error {
	return replaceFile(b.path(encryptionFile), []byte(mode+"\n"), 0o644)
}

// encryptionArgs are what the first installation of the network agent gets
// beside its values file, which says WireGuard. With IPsec the agent cannot
// start without its key, so the key is there first.
func (b *boot) encryptionArgs(ctx context.Context) ([]string, error) {
	mode, err := b.nodeEncryption(ctx)
	switch {
	case err != nil || mode == wireguardMode:
		return nil, err
	case mode == noneMode:
		return []string{"--set", "encryption.enabled=false"}, nil
	}
	err = b.retry(ctx, 5, every(10*time.Second), func() error { return b.ipsecKey(ctx) })
	return []string{"--set", "encryption.type=ipsec", "--set", "encryption.nodeEncryption=false"}, err
}

// encryptionValues writes the same for the kit's own release of the network
// agent. WireGuard is that release's default, so nothing is written for it.
func (b *boot) encryptionValues(ctx context.Context) error {
	mode, err := b.nodeEncryption(ctx)
	if err != nil || mode == wireguardMode {
		return err
	}
	return b.applyEncryption(ctx, mode)
}

func (b *boot) applyEncryption(ctx context.Context, mode string) error {
	if mode == ipsecMode {
		if err := b.ipsecKey(ctx); err != nil {
			return err
		}
	}
	_, err := b.kubectl(ctx, []byte(ciliumMachineValues(mode)), false, "apply", "-f", "-")
	return err
}

// ciliumMachineValues is the ConfigMap the kit's release bp-cilium reads its
// optional values from. The pack of a given machine leaves it out of Git,
// because its one value is a fact of the machine's kernel, as the entries of
// sovereign-variables are facts of the installation. It never holds a key.
func ciliumMachineValues(mode string) string {
	values := "        enabled: false\n"
	if mode != noneMode {
		// Only WireGuard encrypts the nodes' own addresses too.
		values = fmt.Sprintf("        enabled: true\n        type: %s\n        nodeEncryption: %t\n", mode, mode == wireguardMode)
	}
	return `apiVersion: v1
kind: ConfigMap
metadata:
  name: cilium-mesh-values
  namespace: flux-system
  labels:
    reconcile.fluxcd.io/watch: Enabled
data:
  values.yaml: |
    cilium:
      encryption:
` + values
}

// keyLine is a key as the network agent reads it: its number, + for a key of
// its own on each way between two machines, the cipher, the key, the length of
// the check value. A key of one length and cipher follows another without a gap.
var keyLine = regexp.MustCompile(`^([1-9][0-9]?)\+ rfc4106\(gcm\(aes\)\) [0-9a-f]{40} 128\n?$`)

func newKeyLine(id int) []byte {
	key := make([]byte, 20) // 16 of AES-128, 4 of the salt
	_, _ = rand.Read(key)   // never fails: the program ends when the system has no random bytes
	return fmt.Appendf(nil, "%d+ rfc4106(gcm(aes)) %x 128\n", id, key)
}

// keyID is the number of a key. The error never holds the line.
func keyID(line []byte) (int, error) {
	x := keyLine.FindSubmatch(line)
	if x == nil {
		return 0, errors.New("the key in the Secret " + ipsecKeyFile + " has not the form this program writes")
	}
	id, err := strconv.Atoi(string(x[1]))
	if err != nil || id > highestKeyID {
		return 0, errors.New("the key in the Secret " + ipsecKeyFile + " has a number outside 1 to 15")
	}
	return id, nil
}

// ipsecKey makes the key of the cluster when there is none. It goes to the API
// server over the standard input, and with create, not apply: apply would leave
// a copy of it in an annotation.
func (b *boot) ipsecKey(ctx context.Context) error {
	have, err := b.kubectl(ctx, nil, true, "-n", "kube-system", "get", "secret", ipsecKeyFile, "--ignore-not-found", "-o", "name")
	if err != nil || len(bytes.TrimSpace(have)) > 0 {
		return err
	}
	data, err := json.Marshal(map[string]any{"apiVersion": "v1", "kind": "Secret", "type": "Opaque",
		"metadata": map[string]any{"name": ipsecKeyFile, "namespace": "kube-system"},
		"data":     map[string]any{"keys": newKeyLine(1)}})
	if err != nil {
		return err
	}
	_, err = b.kubectl(ctx, data, false, "create", "-f", "-")
	return err
}

// clusterNode is one machine of the cluster and how it encrypts.
type clusterNode struct {
	name  string
	ready bool
	mode  string
	key   int // of IPsec
}

// readEncryption reads how the cluster is told to encrypt, and how each of its
// machines says it does.
func (b *boot) readEncryption(ctx context.Context) (mode string, nodes []clusterNode, err error) {
	get := func(into any, args ...string) error {
		out, err := b.kubectl(ctx, nil, true, append(args, "-o", "json")...)
		if err != nil {
			return err
		}
		return json.Unmarshal(out, into)
	}
	var config struct{ Data map[string]string }
	if err := get(&config, "-n", "kube-system", "get", "configmap", "cilium-config"); err != nil {
		return "", nil, fmt.Errorf("read how the cluster encrypts: %w", err)
	}
	if config.Data == nil {
		return "", nil, errors.New("read how the cluster encrypts: the settings of the network agent are empty")
	}
	wireguard, ipsec := config.Data["enable-wireguard"] == "true", config.Data["enable-ipsec"] == "true"
	switch {
	case wireguard && ipsec:
		return "", nil, errors.New("the network agent is told to encrypt with WireGuard and with IPsec at once")
	case wireguard:
		mode = wireguardMode
	case ipsec:
		mode = ipsecMode
	default:
		mode = noneMode
	}
	var list struct {
		Items []struct {
			Metadata struct{ Name string }
			Status   struct {
				Conditions []struct{ Type, Status string }
			}
		}
	}
	if err := get(&list, "get", "nodes"); err != nil {
		return "", nil, fmt.Errorf("read the nodes: %w", err)
	}
	var agents struct {
		Items []struct {
			Metadata struct {
				Name        string
				Annotations map[string]string
			}
			Spec struct{ Encryption struct{ Key int } }
		}
	}
	if err := get(&agents, "get", "ciliumnodes.cilium.io"); err != nil {
		return "", nil, fmt.Errorf("read the nodes of the network agent: %w", err)
	}
	for _, n := range list.Items {
		node := clusterNode{name: n.Metadata.Name, mode: noneMode}
		for _, c := range n.Status.Conditions {
			node.ready = node.ready || c.Type == "Ready" && c.Status == "True"
		}
		for _, a := range agents.Items {
			if a.Metadata.Name != node.name {
				continue
			}
			if a.Metadata.Annotations["network.cilium.io/wg-pub-key"] != "" {
				node.mode = wireguardMode
			} else if k := a.Spec.Encryption.Key; k >= 1 && k <= highestKeyID {
				node.mode, node.key = ipsecMode, k
			}
		}
		nodes = append(nodes, node)
	}
	if nodes == nil {
		return "", nil, errors.New("the cluster names no node")
	}
	return mode, nodes, nil
}

// encryptionLines say it to the owner.
func encryptionLines(mode string, nodes []clusterNode) []string {
	var f findings
	for _, n := range nodes {
		reason := ""
		if n.mode == ipsecMode {
			reason = "key " + strconv.Itoa(n.key)
		}
		if !n.ready {
			reason = strings.TrimPrefix(reason+", not ready", ", ")
		}
		state := findingOK
		if n.mode != mode || mode == noneMode {
			state = findingStated
		}
		f.add("node", state, n.name, strings.TrimSuffix(n.mode+": "+reason, ": "), "")
	}
	return append(f.lines(), "encryption: "+mode)
}

// encryption is the action machine-encryption: without a flag it tells how the
// cluster of this machine encrypts, --turn-on ends a cluster's time without
// encryption, and --rotate-key gives a cluster with IPsec its next key.
func (m *machine) encryption(ctx context.Context, turnOn, rotate bool) ([]string, error) {
	b := &boot{root: m.root, r: m.r, log: m.log, sleep: m.sleep}
	given, err := b.givenMachine()
	if err != nil {
		return nil, err
	}
	if !given {
		return nil, errors.New("this machine was not made fit by firstboot machine-prepare: how its cluster encrypts is set by its provider pack")
	}
	if turnOn || rotate {
		unlock, err := b.hold()
		if err != nil {
			return nil, err
		}
		defer unlock()
	}
	mode, nodes, err := b.readEncryption(ctx)
	if err != nil {
		return nil, err
	}
	switch {
	case turnOn:
		err = b.turnOn(ctx, mode, nodes)
	case rotate:
		err = b.rotateKey(ctx, mode, nodes)
	default:
		return encryptionLines(mode, nodes), nil
	}
	if err != nil {
		return encryptionLines(mode, nodes), err
	}
	if mode, nodes, err = b.readEncryption(ctx); err != nil {
		return nil, err
	}
	return encryptionLines(mode, nodes), nil
}

// turnOn brings a cluster of one machine from no encryption to the way its
// kernel has now. A run that broke off is finished by the next.
func (b *boot) turnOn(ctx context.Context, mode string, nodes []clusterNode) error {
	if mode != noneMode && !slices.ContainsFunc(nodes, func(n clusterNode) bool { return n.mode != mode }) {
		b.logf("the cluster encrypts with %s already, nothing was changed", mode)
		return nil
	}
	if len(nodes) != 1 {
		return fmt.Errorf("the cluster has %d machines, and only the kernel of this one can be read here: take the others out, turn the encryption on, and let them join again; nothing was changed", len(nodes))
	}
	if mode == noneMode {
		var err error
		mode, err = kernelEncryption(ctx, b.r, func() bool {
			_, err := os.Stat(b.path(xfrmFile))
			return err == nil
		})
		if err != nil {
			return err
		}
		if mode == noneMode {
			return errors.New("the kernel of this machine has neither WireGuard nor IPsec, so nothing was changed. To repair: " + turnOnRepair)
		}
	}
	if err := b.applyEncryption(ctx, mode); err != nil {
		return err
	}
	if err := b.keepEncryption(mode); err != nil {
		return err
	}
	for _, args := range [][]string{
		// Flux brings the value into the settings of the agent; the agent reads
		// them only when it starts.
		{"wait", "--for=jsonpath={.data.enable-" + mode + "}=true", "configmap/cilium-config", agentTimeout},
		{"rollout", "restart", "daemonset/cilium"},
		{"rollout", "status", "daemonset/cilium", agentTimeout},
	} {
		if _, err := b.kubectl(ctx, nil, false, append([]string{"-n", "kube-system"}, args...)...); err != nil {
			return fmt.Errorf("the encryption is ordered and not on yet; run the same again, it goes on from here: %w", err)
		}
	}
	_, now, err := b.readEncryption(ctx)
	if err == nil && now[0].mode != mode {
		err = errors.New("the network agent was started again and does not say that it encrypts with " + mode)
	}
	return err
}

// rotateKey gives the cluster its next key. Every agent reads it from its
// mounted file, tells the others its number, and takes the old one for five
// minutes more, so running traffic goes on. Not before every machine has the
// present key: an agent keeps two, so a machine that is two behind is cut off.
func (b *boot) rotateKey(ctx context.Context, mode string, nodes []clusterNode) error {
	if mode != ipsecMode {
		return errors.New("the cluster encrypts with " + mode + ", which has no shared key to change; nothing was changed")
	}
	out, err := b.kubectl(ctx, nil, true, "-n", "kube-system", "get", "secret", ipsecKeyFile, "-o", "json", "--ignore-not-found")
	if err != nil {
		return fmt.Errorf("read the Secret %s: %w", ipsecKeyFile, err)
	}
	var secret struct {
		Metadata struct {
			ResourceVersion string `json:"resourceVersion"`
			UID             string `json:"uid"`
		} `json:"metadata"`
		Data map[string][]byte `json:"data"`
	}
	// A Secret that is gone: the agents that run have its key still, and one that
	// starts cannot. The next key, in a new Secret, repairs it.
	lost := len(bytes.TrimSpace(out)) == 0
	id := nodes[0].key
	if !lost {
		if json.Unmarshal(out, &secret) != nil || secret.Metadata.ResourceVersion == "" {
			return errors.New("the Secret " + ipsecKeyFile + " could not be read")
		}
		if id, err = keyID(secret.Data["keys"]); err != nil {
			return err
		}
	}
	for _, n := range nodes {
		if n.mode != ipsecMode || n.key != id {
			return fmt.Errorf("the machine %s has not taken the present key %d yet, so nothing was changed: when it runs, wait until it has; when it is gone for good, take it out of the cluster", n.name, id)
		}
	}
	var agent struct {
		Metadata struct{ Generation int64 }
		Status   struct{ ObservedGeneration, UpdatedNumberScheduled, DesiredNumberScheduled int64 }
	}
	out, err = b.kubectl(ctx, nil, true, "-n", "kube-system", "get", "daemonset", "cilium", "-o", "json")
	if err == nil {
		err = json.Unmarshal(out, &agent)
	}
	if err != nil {
		return fmt.Errorf("read the network agent: %w", err)
	}
	if s := agent.Status; s.ObservedGeneration != agent.Metadata.Generation || s.UpdatedNumberScheduled != s.DesiredNumberScheduled {
		return errors.New("the network agent is being updated, so nothing was changed: run this again when that has ended")
	}
	next := id%highestKeyID + 1
	verb, metadata := "create", map[string]any{"name": ipsecKeyFile, "namespace": "kube-system"}
	if !lost {
		// The version makes a change by anybody else in between an error.
		verb, metadata["uid"], metadata["resourceVersion"] = "replace", secret.Metadata.UID, secret.Metadata.ResourceVersion
	}
	data, err := json.Marshal(map[string]any{"apiVersion": "v1", "kind": "Secret", "type": "Opaque",
		"metadata": metadata, "data": map[string]any{"keys": newKeyLine(next)}})
	if err != nil {
		return err
	}
	if _, err := b.kubectl(ctx, data, false, verb, "-f", "-"); err != nil {
		return fmt.Errorf("write the key %d: %w", next, err)
	}
	for _, n := range nodes {
		if !n.ready {
			b.logf("%s is not ready: it takes the key %d when it is back", n.name, next)
			continue
		}
		if _, err := b.kubectl(ctx, nil, false, "wait", "--for=jsonpath={.spec.encryption.key}="+strconv.Itoa(next), "ciliumnodes.cilium.io/"+n.name, agentTimeout); err != nil {
			return fmt.Errorf("the key %d is written and %s has not taken it yet: %w", next, n.name, err)
		}
	}
	return nil
}
