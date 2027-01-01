package bootstrapkit

// NET-629: nobody notices the switch of a firewall. In the model of
// sovereign_firewall_switch_net626_test.go the Gateway now takes the ports the
// release gives it and no others, the release reads the word of the front as
// slot 12a names it, and after every single step the public ports of every edge
// node must have a listener that answers.

import (
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	sigsyaml "sigs.k8s.io/yaml"
)

const fgSlot = "clusters/_template/bootstrap-kit/12a-bp-sovereign-tls-vars.yaml"

// prefix is the name the Kustomizations of a side begin with.
func (s fsSide) prefix() string {
	if s.value == fsOwn.value {
		return "sovereign-console-firewall"
	}
	return "sovereign-firewall"
}

// fsFronts is what the kubelet reports of the proof's DaemonSet: a Pod is ready
// where the front listens, so on no node without the firewall object, and not
// on the bare ones.
func (r *fsRegion) fsFronts(name string) int64 {
	for _, s := range []fsSide{fsOwn, fsShared} {
		if _, there := r.objects["WebApplicationFirewall kube-system/"+s.object]; there && !r.noFile && name == s.prefix()+"-front" {
			return 2 - r.bare
		}
	}
	return 0
}

// words writes the ConfigMaps slot 12a names in valuesFrom, those that exist,
// as value files in their order.
func (r *fsRegion) words(dir string) []string {
	r.t.Helper()
	var args []string
	for _, d := range readYAMLDocs(r.t, filepath.Join(repoRoot(r.t), fgSlot)) {
		from, _ := ftbDig(d, "spec", "valuesFrom").([]any)
		for _, item := range from {
			ref := item.(map[string]any)
			name, _ := ref["name"].(string)
			if ref["kind"] != "ConfigMap" || ref["optional"] != true {
				r.t.Fatalf("slot 12a reads %v: want an optional ConfigMap, there only while a firewall is on", ref)
			}
			o, there := r.objects["ConfigMap flux-system/"+name]
			if !there {
				continue
			}
			if ftbDig(o.doc, "metadata", "labels", "reconcile.fluxcd.io/watch") != "Enabled" {
				r.t.Errorf("%s: without the watch label the release reads it at its next interval only", name)
			}
			text, _ := ftbDig(o.doc, "data", "values.yaml").(string)
			file := filepath.Join(dir, name+".yaml")
			if err := os.WriteFile(file, []byte(text), 0o600); err != nil {
				r.t.Fatal(err)
			}
			args = append(args, "--values", file)
		}
	}
	return args
}

// listening is the pair the release gives a Gateway's listeners.
func (r *fsRegion) listening(s fsSide) [2]int64 {
	r.t.Helper()
	key := map[string]string{fsShared.value: "PARENT_DOMAINS_LISTENERS_YAML", fsOwn.value: "CONSOLE_LISTENERS_YAML"}[s.value]
	text, _ := r.vars[key].(string)
	var listeners []struct {
		Port     int64  `json:"port"`
		Protocol string `json:"protocol"`
	}
	if err := sigsyaml.Unmarshal([]byte(text), &listeners); err != nil || len(listeners) == 0 {
		r.t.Fatalf("%s holds no listener (%v)", key, err)
	}
	var out [2]int64
	for _, l := range listeners {
		i := 0
		if l.Protocol == "HTTP" {
			i = 1
		}
		if out[i] != 0 && out[i] != l.Port {
			r.t.Fatalf("%s: listeners of one protocol on %d and %d", key, out[i], l.Port)
		}
		out[i] = l.Port
	}
	return out
}

// answered fails when an edge node has nobody on the public ports.
func (r *fsRegion) answered(moment string) {
	r.t.Helper()
	listeners := ftbDig(r.objects["Gateway kube-system/"+r.side.gateway].doc, "spec", "listeners").([]any)
	gateway := listeners[0].(map[string]any)["port"] == r.side.public[0] && listeners[1].(map[string]any)["port"] == r.side.public[1]
	if !gateway && r.fsFronts(r.side.prefix()+"-front") != 2 {
		r.t.Errorf("%s: an edge node refuses connections on %v: the Gateway left and no front listens", moment, r.side.public)
	}
}

// steps carries out every Kustomization, some rounds long, in one of the two
// orders, and looks at the public ports after each.
func (r *fsRegion) steps(moment string, backwards bool) {
	r.t.Helper()
	var names []string
	for n := range r.ks {
		names = append(names, n)
	}
	slices.Sort(names)
	if backwards {
		slices.Reverse(names)
	}
	for range len(names) {
		for _, n := range names {
			r.apply(n)
			r.answered(moment + ", after " + n)
		}
	}
}

// follow upgrades the release and lets the Gateway take its ports.
func (r *fsRegion) follow(moment string, want [2]int64) {
	r.t.Helper()
	r.release(r.ports[r.side.value])
	if got := r.listening(r.side); got != want {
		r.t.Errorf("%s: the release puts the Gateway on %v, want %v", moment, got, want)
	}
	r.gateway(r.listening(r.side))
	r.answered(moment)
	other := fsOwn
	if r.side.value == fsOwn.value {
		other = fsShared
	}
	if got := r.listening(other); got != other.public {
		r.t.Errorf("%s: the other Gateway went to %v", moment, got)
	}
}

func (r *fsRegion) wantMark(moment string, want bool) {
	r.t.Helper()
	if _, got := r.objects["ConfigMap flux-system/"+r.side.prefix()+"-ports"]; got != want {
		r.t.Errorf("%s: the word of the front exists: %v, want %v", moment, got, want)
	}
}

func TestNobodyNoticesTheSwitchOfAFirewall(t *testing.T) {
	chart := fsChart(t)
	for i := range 4 {
		side, backwards := []fsSide{fsShared, fsOwn}[i/2], i%2 == 1
		t.Run(side.gateway+map[bool]string{false: "/forwards", true: "/backwards"}[backwards], func(t *testing.T) {
			r := fsNew(t, chart, true)
			r.side = side
			on := func(moment string) {
				t.Helper()
				// No node holds the filter file: no front, the Gateway stays.
				r.noFile = true
				r.release(side.inner)
				r.gateway(r.listening(side))
				r.answered(moment)
				r.steps(moment+", no filter file", backwards)
				r.want(moment+", no filter file", "absent")
				r.follow(moment+", no filter file", side.public)
				// The front stands on one edge node of two: the Gateway stays.
				r.noFile, r.bare = false, 1
				r.steps(moment+", one node without the front", backwards)
				r.want(moment+", one node without the front", "the first form")
				r.wantMark(moment+", one node without the front", false)
				r.follow(moment+", one node without the front", side.public)
				// On every one: only now the Gateway goes.
				r.bare = 0
				r.steps(moment+", the front everywhere", backwards)
				r.wantMark(moment+", the front everywhere", true)
				r.follow(moment+", the front everywhere", side.inner)
				r.steps(moment+", the Gateway gone", backwards)
			}
			on("on")

			// An edge node joins and has no front yet: the others stay behind it.
			r.bare = 1
			for _, n := range []string{side.prefix() + "-front", side.prefix() + "-ports"} {
				r.apply(n)
			}
			r.wantMark("a node joins", true)
			r.release(side.inner)
			if got := r.listening(side); got != side.inner {
				t.Errorf("a node joins: the release puts the Gateway on %v", got)
			}
			r.bare = 0

			// Off: the release names the public ports at once, whatever the
			// front said, and the front stays until the Gateway is there.
			r.release(side.public)
			if got := r.listening(side); got != side.public {
				t.Errorf("off: the release puts the Gateway on %v, want %v", got, side.public)
			}
			r.steps("off, the Gateway not back yet", backwards)
			r.want("off, the Gateway not back yet", "the first form")
			r.wantMark("off, the Gateway not back yet", false)
			r.follow("off", side.public)
			r.steps("off, the Gateway back", backwards)
			r.want("off, the Gateway back", "absent")
			if _, there := r.objects["DaemonSet kube-system/"+side.prefix()+"-front"]; there {
				t.Error("off: the proof of the front stays behind")
			}
			on("on again")
		})
	}
}

// The word of a front never outlives it: the front goes only after its word, or
// "on" again would move the Gateway to a front that is not there.
func TestTheWordOfTheFrontGoesFirst(t *testing.T) {
	r := fsNew(t, fsChart(t), true)
	r.release(r.side.inner)
	r.steps("on", false)
	r.follow("on", r.side.inner)
	r.release(r.side.public)
	r.gateway(r.side.public)
	for range 2 {
		for _, n := range []string{"sovereign-firewall-off", "sovereign-firewall", "sovereign-firewall-intent"} {
			r.apply(n)
		}
	}
	r.want("off, the word still there", "the first form")
	r.steps("off", false)
	r.want("off", "absent")
}

// The proof looks at the front's socket alone: the Gateway listens on the same
// ports at the same time.
func TestTheProofSeesTheFrontAndNotTheGateway(t *testing.T) {
	const zero = "00000000000000000000000000000000"
	line := func(local, port, remote, state string) string {
		return "   3: " + local + ":" + port + " " + remote + " " + state + " 00000000:00000000 00:00000000 00000000     0        0 51422 1 0000000000000000 100 0 0 10 0"
	}
	for _, c := range []struct {
		side fsSide
		hex  [2]string
	}{{fsShared, [2]string{"01BB", "0050"}}, {fsOwn, [2]string{"20FB", "1F90"}}} {
		r := fsNew(t, fsChart(t), true)
		r.side = c.side
		r.release(c.side.inner)
		r.steps("on", false)
		key := "DaemonSet kube-system/" + c.side.prefix() + "-front"
		pod, _ := ftbDig(r.objects[key].doc, "spec", "template", "spec").(map[string]any)
		if pod["hostNetwork"] != true {
			t.Errorf("%s: outside the node's network it reads its own sockets", key)
		}
		if ftbDig(pod, "nodeSelector", "catalyst.openova.io/node-role") != "edge" || len(pod["nodeSelector"].(map[string]any)) != 1 {
			t.Errorf("%s: the nodes are %v, want every edge node", key, pod["nodeSelector"])
		}
		containers, _ := pod["containers"].([]any)
		if len(containers) != 2 {
			t.Fatalf("%s: %d containers, want one per port", key, len(containers))
		}
		for i, item := range containers {
			var command []string
			for _, w := range ftbDig(item.(map[string]any), "readinessProbe", "exec", "command").([]any) {
				command = append(command, w.(string))
			}
			if len(command) != 4 || command[0] != "grep" || command[1] != "-qE" || command[3] != "/proc/net/tcp6" {
				t.Fatalf("%s: the probe is %q", key, command)
			}
			proof := regexp.MustCompile("(?m)" + command[2])
			for _, l := range []struct {
				name, line string
				want       bool
			}{
				{"the front listens", line(zero, c.hex[i], zero+":0000", "0A"), true},
				{"another port", line(zero, "18EB", zero+":0000", "0A"), false},
				{"the port of the other container", line(zero, c.hex[1-i], zero+":0000", "0A"), false},
				{"bound to one address", line("0000000000000000FFFF00000100007F", c.hex[i], zero+":0000", "0A"), false},
				{"a connection", line("0000000000000000FFFF00000100007F", c.hex[i], "0000000000000000FFFF00000100007F:9C40", "01"), false},
			} {
				if got := proof.MatchString("  sl  local_address  remote_address\n" + l.line + "\n"); got != l.want {
					t.Errorf("%s: %s: %v, want %v", key, l.name, got, l.want)
				}
			}
		}
		if strings.Contains(sfRead(t, "clusters/_template/sovereign-firewall/front/front-held.yaml"), "containerPort") {
			t.Error("the proof opens a port of the node")
		}
	}
}
