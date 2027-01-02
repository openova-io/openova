package firstboot

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// kernel is a machine's modprobe: missing are the modules it has not, broken
// says no to everything, as a modprobe without its list of modules does.
type kernel struct {
	missing []string
	broken  bool
}

func (k kernel) Run(_ context.Context, c Cmd) ([]byte, error) {
	if c.Name == "modprobe" && (k.broken || slices.Contains(k.missing, c.Args[len(c.Args)-1])) {
		return nil, errors.New("exit status 1")
	}
	return nil, nil
}

func (kernel) Start(Cmd) error { return errors.New("nothing outlives this") }

func TestTheKernelDecidesHowAClusterEncrypts(t *testing.T) {
	type test struct {
		kernel
		xfrm bool
		want string
	}
	tests := map[string]test{
		"WireGuard":                           {kernel{}, true, wireguardMode},
		"WireGuard and no IPsec":              {kernel{missing: ipsecModules}, false, wireguardMode},
		"no WireGuard":                        {kernel{missing: []string{"wireguard"}}, true, ipsecMode},
		"neither, no framework":               {kernel{missing: []string{"wireguard"}}, false, noneMode},
		"a modprobe that says no to all":      {kernel{broken: true}, true, ""},
		"the same, without the framework":     {kernel{broken: true}, false, ""},
		"a list of modules without the known": {kernel{missing: []string{"wireguard", knownModule}}, true, ""},
	}
	for _, module := range ipsecModules {
		tests["neither, no "+module] = test{kernel{missing: []string{"wireguard", module}}, true, noneMode}
	}
	for name, c := range tests {
		t.Run(name, func(t *testing.T) {
			mode, err := kernelEncryption(context.Background(), c.kernel, func() bool { return c.xfrm })
			if mode != c.want || (err != nil) != (c.want == "") {
				t.Errorf("%q, %v; want %q", mode, err, c.want)
			}
		})
	}
}

func TestTheOwnerIsToldHowTheMachineEncrypts(t *testing.T) {
	for name, c := range map[string]struct {
		missing []string
		xfrm    bool
		state   string
		mode    string
	}{
		"WireGuard": {nil, false, findingOK, wireguardMode},
		"IPsec":     {[]string{"wireguard"}, true, findingStated, ipsecMode},
		"neither":   {[]string{"wireguard"}, false, findingStated, noneMode},
		"unread":    {[]string{"wireguard", knownModule}, false, findingRefused, ""},
	} {
		t.Run(name, func(t *testing.T) {
			s := newStandIn(t)
			for _, x := range c.missing {
				s.missing[x] = true
			}
			if c.xfrm {
				s.put(xfrmFile, "")
			}
			f := s.m.check(context.Background(), testPlan(diskA), nil)
			i := slices.IndexFunc(f, func(x finding) bool { return x.Check == "node-encryption" })
			if i < 0 || f[i].State != c.state || f[i].Subject != c.mode {
				t.Fatalf("%+v", f)
			}
			if c.mode == noneMode && !strings.Contains(f[i].Repair, "--turn-on") {
				t.Error("the owner is not told what repairs it")
			}
		})
	}
}

// cluster is the API server of a cluster with IPsec or without encryption, as
// far as this program asks it. Its agents follow what is written.
type cluster struct {
	t *testing.T
	kernel
	config map[string]string
	nodes  []clusterNode
	secret []byte // the line of the key; nil: there is no Secret
	update bool   // the agent is being updated
	race   bool   // somebody else writes the Secret in between
	cut    string // the first command that holds it fails, once
	deaf   bool   // the agents do not take what is written
	lines  []string
	writes []string
	log    bytes.Buffer
}

func (c *cluster) node(name string) *clusterNode {
	i := slices.IndexFunc(c.nodes, func(n clusterNode) bool { return n.name == name })
	if i < 0 {
		c.t.Fatalf("no node %s", name)
	}
	return &c.nodes[i]
}

func (c *cluster) Run(ctx context.Context, x Cmd) ([]byte, error) {
	if x.Name != "kubectl" {
		return c.kernel.Run(ctx, x)
	}
	line := strings.Join(x.Args[1:], " ")
	c.lines = append(c.lines, line)
	if c.cut != "" && strings.Contains(line, c.cut) {
		c.cut = ""
		return nil, errors.New("the run broke off")
	}
	answer := func(v any) ([]byte, error) { return json.Marshal(v) }
	type object = map[string]any
	switch {
	case strings.Contains(line, "get configmap cilium-config"):
		return answer(object{"data": c.config})
	case strings.Contains(line, "get nodes"):
		var items []object
		for _, n := range c.nodes {
			items = append(items, object{"metadata": object{"name": n.name},
				"status": object{"conditions": []object{{"type": "Ready", "status": map[bool]string{true: "True", false: "Unknown"}[n.ready]}}}})
		}
		return answer(object{"items": items})
	case strings.Contains(line, "get ciliumnodes"):
		var items []object
		for _, n := range c.nodes {
			item := object{"metadata": object{"name": n.name}, "spec": object{"encryption": object{"key": n.key}}}
			if n.mode == wireguardMode {
				item["metadata"].(object)["annotations"] = object{"network.cilium.io/wg-pub-key": "x"}
			}
			items = append(items, item)
		}
		return answer(object{"items": items})
	case strings.Contains(line, "get daemonset cilium"):
		updated := len(c.nodes)
		if c.update {
			updated--
		}
		return answer(object{"metadata": object{"generation": 2}, "status": object{"observedGeneration": 2, "updatedNumberScheduled": updated, "desiredNumberScheduled": len(c.nodes)}})
	case strings.Contains(line, "get secret "+ipsecKeyFile+" --ignore-not-found"):
		if c.secret == nil {
			return nil, nil
		}
		return []byte("secret/" + ipsecKeyFile + "\n"), nil
	case strings.Contains(line, "get secret "+ipsecKeyFile):
		if c.secret == nil {
			return nil, nil
		}
		return answer(object{"metadata": object{"resourceVersion": "7", "uid": "u"}, "data": object{"keys": c.secret}})
	case line == "create -f -", line == "replace -f -":
		c.writes = append(c.writes, line)
		var s struct {
			Metadata struct{ Name, ResourceVersion string }
			Data     map[string][]byte
		}
		if err := json.Unmarshal(x.Stdin, &s); err != nil || s.Metadata.Name != ipsecKeyFile {
			c.t.Fatalf("%s: %v", x.Stdin, err)
		}
		if line == "create -f -" && c.secret != nil || line == "replace -f -" && (c.race || s.Metadata.ResourceVersion != "7") {
			return nil, errors.New("conflict")
		}
		c.secret = s.Data["keys"]
		id, err := keyID(c.secret)
		if err != nil {
			c.t.Fatal(err)
		}
		for i := range c.nodes {
			if n := &c.nodes[i]; n.ready && n.mode == ipsecMode && !c.deaf {
				n.key = id
			}
		}
	case line == "apply -f -":
		c.writes = append(c.writes, line)
		on := strings.Contains(string(x.Stdin), "enabled: true")
		ipsec := strings.Contains(string(x.Stdin), "type: ipsec")
		c.config = map[string]string{"enable-wireguard": strconv.FormatBool(on && !ipsec), "enable-ipsec": strconv.FormatBool(on && ipsec)}
	case strings.Contains(line, "rollout restart daemonset/cilium"):
		c.writes = append(c.writes, line)
		if c.deaf {
			return nil, nil
		}
		for i := range c.nodes {
			n := &c.nodes[i]
			switch {
			case c.config["enable-ipsec"] == "true":
				n.mode = ipsecMode
				n.key, _ = keyID(c.secret)
			case c.config["enable-wireguard"] == "true":
				n.mode = wireguardMode
			}
		}
	case strings.Contains(line, "wait --for=jsonpath={.spec.encryption.key}="):
		_, rest, _ := strings.Cut(line, "key}=")
		id, name, _ := strings.Cut(strings.TrimSuffix(rest, " "+agentTimeout), " ciliumnodes.cilium.io/")
		if strconv.Itoa(c.node(name).key) != id {
			return nil, errors.New("timed out")
		}
	}
	return nil, nil
}

// ask runs the action on a given machine of the cluster.
func (c *cluster) ask(turnOn, rotate bool) (string, error) {
	c.t.Helper()
	s := newStandIn(c.t)
	data, err := json.Marshal(&record{NodeIP: "192.0.2.10", Ready: true})
	s.must(err)
	s.put(machineRecord, string(data))
	s.put(xfrmFile, "")
	s.m.r, s.m.log = c, &c.log
	out, err := s.m.encryption(context.Background(), turnOn, rotate)
	said := strings.Join(out, "\n") + c.log.String() + strings.Join(c.lines, "\n")
	if err != nil {
		said += err.Error()
	}
	if key := strings.Fields(string(c.secret)); len(key) > 2 && strings.Contains(said, key[2]) {
		c.t.Error("the key is in what the program says")
	}
	return strings.Join(out, "\n"), err
}

func withIPsec(t *testing.T, id int, nodes ...clusterNode) *cluster {
	return &cluster{t: t, config: map[string]string{"enable-ipsec": "true"}, secret: newKeyLine(id), nodes: nodes}
}

func TestTheStatusNamesEveryNodesWay(t *testing.T) {
	c := withIPsec(t, 3, clusterNode{"one", true, ipsecMode, 3}, clusterNode{"two", false, wireguardMode, 0}, clusterNode{"three", true, noneMode, 0})
	out, err := c.ask(false, false)
	if err != nil || len(c.writes) > 0 {
		t.Fatalf("%v, %v", err, c.writes)
	}
	for _, want := range []string{"key 3", "wireguard: not ready", "encryption: ipsec"} {
		if !strings.Contains(out, want) {
			t.Errorf("%q is not in:\n%s", want, out)
		}
	}
	if strings.Count(out, findingStated) != 2 {
		t.Errorf("the two nodes that do otherwise are not marked:\n%s", out)
	}
	c.config = map[string]string{"enable-ipsec": "true", "enable-wireguard": "true"}
	if _, err := c.ask(false, false); err == nil {
		t.Error("two ways at once are no error")
	}
	c.config = nil
	if _, err := c.ask(false, false); err == nil {
		t.Error("settings that are empty are read as no encryption")
	}
}

func TestTurnOnGivesTheClusterWhatTheKernelHas(t *testing.T) {
	plain := func(t *testing.T, missing ...string) *cluster {
		return &cluster{t: t, config: map[string]string{"enable-wireguard": "false"}, nodes: []clusterNode{{"one", true, noneMode, 0}}, kernel: kernel{missing: missing}}
	}
	for want, missing := range map[string][]string{wireguardMode: nil, ipsecMode: {"wireguard"}} {
		t.Run(want, func(t *testing.T) {
			c := plain(t, missing...)
			out, err := c.ask(true, false)
			if err != nil || c.nodes[0].mode != want || !strings.Contains(out, "encryption: "+want) || (c.secret != nil) != (want == ipsecMode) {
				t.Fatalf("%v, %+v\n%s", err, c.nodes, out)
			}
			c.writes = nil
			if _, err := c.ask(true, false); err != nil || len(c.writes) > 0 {
				t.Errorf("a second run: %v, %v", err, c.writes)
			}
		})
	}
	t.Run("neither", func(t *testing.T) {
		c := plain(t, "wireguard", "esp4")
		if _, err := c.ask(true, false); err == nil || !strings.Contains(err.Error(), "To repair") || len(c.writes) > 0 {
			t.Errorf("%v, %v", err, c.writes)
		}
	})
	t.Run("two machines", func(t *testing.T) {
		c := plain(t)
		c.nodes = append(c.nodes, clusterNode{"two", true, noneMode, 0})
		if _, err := c.ask(true, false); err == nil || len(c.writes) > 0 {
			t.Errorf("%v, %v", err, c.writes)
		}
	})
	t.Run("an agent that does not follow", func(t *testing.T) {
		c := plain(t, "wireguard")
		c.deaf = true
		if _, err := c.ask(true, false); err == nil {
			t.Error("reported as on")
		}
	})
	for _, cut := range []string{"create -f -", "apply -f -", "wait --for", "rollout restart", "rollout status"} {
		t.Run("broken off at "+cut, func(t *testing.T) {
			c := plain(t, "wireguard")
			c.cut = cut
			if _, err := c.ask(true, false); err == nil {
				t.Fatal("no error")
			}
			if _, err := c.ask(true, false); err != nil || c.nodes[0].mode != ipsecMode {
				t.Errorf("the next run does not finish it: %v, %+v", err, c.nodes)
			}
		})
	}
}

func TestRotateGivesTheNextKeyOnceEveryNodeHasThisOne(t *testing.T) {
	one := func(key int) clusterNode { return clusterNode{"one", true, ipsecMode, key} }
	for id, next := range map[int]int{1: 2, 9: 10, 14: 15, 15: 1} {
		c := withIPsec(t, id, one(id))
		old := string(c.secret)
		if _, err := c.ask(false, true); err != nil || c.nodes[0].key != next || string(c.secret) == old {
			t.Errorf("after %d comes %d, %v", id, c.nodes[0].key, err)
		}
	}
	t.Run("a node that is down", func(t *testing.T) {
		c := withIPsec(t, 3, one(3), clusterNode{"two", false, ipsecMode, 3})
		if _, err := c.ask(false, true); err != nil || c.nodes[0].key != 4 {
			t.Fatalf("%v, %+v", err, c.nodes)
		}
		// It has key 3. A second change would take 3 from the others.
		have := string(c.secret)
		if _, err := c.ask(false, true); err == nil || !strings.Contains(err.Error(), "two") || string(c.secret) != have {
			t.Fatalf("a second change while a machine is behind: %v", err)
		}
		c.nodes[1].ready, c.nodes[1].key = true, 4
		if _, err := c.ask(false, true); err != nil || c.nodes[1].key != 5 {
			t.Errorf("%v, %+v", err, c.nodes)
		}
	})
	for name, change := range map[string]func(*cluster){
		"WireGuard":                 func(c *cluster) { c.config = map[string]string{"enable-wireguard": "true"} },
		"the agent is updated":      func(c *cluster) { c.update = true },
		"a node encrypts otherwise": func(c *cluster) { c.nodes = append(c.nodes, clusterNode{"two", true, wireguardMode, 0}) },
		"a key of another form":     func(c *cluster) { c.secret = []byte("3 hmac(sha256) 00 cbc(aes) 00") },
		"a number too high":         func(c *cluster) { c.secret = newKeyLine(16) },
		"somebody else writes":      func(c *cluster) { c.race = true },
	} {
		t.Run(name, func(t *testing.T) {
			c := withIPsec(t, 3, one(3))
			change(c)
			have := string(c.secret)
			if _, err := c.ask(false, true); err == nil || string(c.secret) != have {
				t.Errorf("the key was changed: %v", err)
			}
		})
	}
	t.Run("the Secret is gone", func(t *testing.T) {
		c := withIPsec(t, 3, one(3), clusterNode{"two", true, ipsecMode, 3})
		c.secret = nil
		if _, err := c.ask(false, true); err != nil || c.nodes[1].key != 4 {
			t.Errorf("%v, %+v", err, c.nodes)
		}
		c.secret, c.nodes[1].key = nil, 3
		if _, err := c.ask(false, true); err == nil || c.secret != nil {
			t.Errorf("a key was made while the machines have different ones: %v", err)
		}
	})
	t.Run("a node that does not take it", func(t *testing.T) {
		c := withIPsec(t, 3, one(3))
		c.deaf = true
		if _, err := c.ask(false, true); err == nil {
			t.Error("reported as changed")
		}
	})
}

func TestTheKeyIsTheAgentsForm(t *testing.T) {
	a, b := newKeyLine(1), newKeyLine(1)
	if bytes.Equal(a, b) {
		t.Error("two keys are the same")
	}
	// What the agent splits it into: number, cipher, key and salt, check length.
	f := strings.Fields(string(a))
	if len(f) != 4 || f[0] != "1+" || f[1] != "rfc4106(gcm(aes))" || len(f[2]) != 40 || f[3] != "128" {
		t.Errorf("the form is wrong, %d fields", len(f))
	}
}

func TestMachineEncryptionIsForAGivenMachineOnly(t *testing.T) {
	root := t.TempDir()
	if _, err := Main(context.Background(), []string{machineEncryption, "--root=" + root}, io.Discard); err == nil || !strings.Contains(err.Error(), "provider pack") {
		t.Errorf("a machine of a cloud: %v", err)
	}
	for _, args := range [][]string{
		{machineEncryption, "--turn-on", "--rotate-key"}, {machineEncryption, "--plan=x"}, {machineEncryption, "--erase-data"},
		{"machine-remove", "--turn-on"}, {"machine-check", "--plan=x", "--rotate-key"}, {machineContent, "--want=v1", "--turn-on"},
	} {
		if _, err := Main(context.Background(), append(args, "--root="+root), io.Discard); err == nil || err.Error() != machineUsage {
			t.Errorf("%v: %v", args, err)
		}
	}
}

// noKeyYet is a fake node whose cluster has no key until one is made.
type noKeyYet struct {
	*fakeRunner
	made [][]byte
}

func (n *noKeyYet) Run(ctx context.Context, c Cmd) ([]byte, error) {
	out, err := n.fakeRunner.Run(ctx, c)
	if slices.Contains(c.Args, "--ignore-not-found") && slices.Contains(c.Args, ipsecKeyFile) && n.made == nil {
		return nil, err
	}
	if bytes.Contains(c.Stdin, []byte(ipsecKeyFile)) && err == nil {
		n.made = append(n.made, c.Stdin)
	}
	return out, err
}

// TestABootWithoutWireGuardInstallsWithIPsec: the key is there before the agent,
// it is made once, it is nowhere but on the way to the API server, and a kernel
// that gains WireGuard before the next run does not change the cluster.
func TestABootWithoutWireGuardInstallsWithIPsec(t *testing.T) {
	b, f, log := newTestBoot(t, newLogServer(t, 200).URL, nil)
	given(t, b)
	put(t, b.root, xfrmFile, "")
	f.fail["modprobe -n -q wireguard"] = 1 // the next question finds the module
	r := &noKeyYet{fakeRunner: f}
	b.r = r
	if _, err := runBoot(context.Background(), b, "v1"); err != nil {
		t.Fatalf("%v\n%s", err, log)
	}
	if len(r.made) != 1 {
		t.Fatalf("%d keys were made", len(r.made))
	}
	var secret struct{ Data map[string][]byte }
	if err := json.Unmarshal(r.made[0], &secret); err != nil {
		t.Fatal(err)
	}
	if id, err := keyID(secret.Data["keys"]); err != nil || id != 1 {
		t.Fatalf("%d, %v", id, err)
	}
	key, agent, values := -1, -1, -1
	for i, x := range f.cmds {
		line := x.Name + " " + strings.Join(x.Args, " ")
		if bytes.Equal(x.Stdin, r.made[0]) {
			key = i
			if strings.Contains(line, "apply") {
				t.Error("apply keeps a copy of the key in an annotation")
			}
		}
		if x.Name == "helm" && strings.Contains(line, "--set encryption.type=ipsec --set encryption.nodeEncryption=false") {
			agent = i
		}
		if string(x.Stdin) == ciliumMachineValues(ipsecMode) {
			values = i
		}
	}
	if key < 0 || agent < key || values < agent {
		t.Errorf("key %d, agent %d, the kit's value %d", key, agent, values)
	}
	secretPart := strings.Fields(string(secret.Data["keys"]))[2]
	if strings.Contains(log.String(), secretPart) {
		t.Error("the key is in the log")
	}
	err := filepath.WalkDir(b.root, func(p string, d os.DirEntry, err error) error {
		if err != nil || !d.Type().IsRegular() {
			return err
		}
		data, err := os.ReadFile(filepath.Clean(p))
		if bytes.Contains(data, []byte(secretPart)) {
			t.Errorf("the key is in the file %s", p)
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	if mode, err := b.nodeEncryption(context.Background()); err != nil || mode != ipsecMode {
		t.Errorf("after the kernel gained WireGuard: %q, %v", mode, err)
	}
	put(t, b.root, encryptionFile, "other\n")
	if _, err := b.nodeEncryption(context.Background()); err == nil {
		t.Error("a choice nobody made was taken")
	}
}

// TestAQuestionWithoutAnAnswerStopsTheBoot: a broken modprobe must not become a
// cluster without encryption.
func TestAQuestionWithoutAnAnswerStopsTheBoot(t *testing.T) {
	b, f, _ := newTestBoot(t, newLogServer(t, 200).URL, nil)
	given(t, b)
	for _, module := range append([]string{"wireguard", knownModule}, ipsecModules...) {
		f.fail["modprobe -n -q "+module] = -1
	}
	if _, err := runBoot(context.Background(), b, "v1"); err == nil {
		t.Fatal("the boot went on")
	}
	if f.count("cilium-values.yaml") > 0 {
		t.Error("the agent was installed")
	}
}

func TestTheValuesOfEachWay(t *testing.T) {
	for mode, want := range map[string]string{
		noneMode:      "        enabled: false\n",
		ipsecMode:     "        enabled: true\n        type: ipsec\n        nodeEncryption: false\n",
		wireguardMode: "        enabled: true\n        type: wireguard\n        nodeEncryption: true\n",
	} {
		if got := ciliumMachineValues(mode); !strings.HasSuffix(got, "    cilium:\n      encryption:\n"+want) {
			t.Error(fmt.Sprint(mode, ":\n", got))
		}
	}
}
