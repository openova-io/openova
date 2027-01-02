package firstboot

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"sigs.k8s.io/yaml"

	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/etcdsnapshotkey"
)

const (
	stateDir       = "/var/lib/catalyst/firstboot"
	doneDir        = stateDir + "/done"
	runDir         = stateDir + "/run"
	defaultValues  = stateDir + "/values.json"
	contentVersion = "/etc/node-content/version"
	k3sKubeconfig  = "/etc/rancher/k3s/k3s.yaml"
	catalystDir    = "/var/lib/catalyst"
	nodeLog        = "/var/log/cloud-init-output.log"
	// failMarkDir holds the marks of a failed or completed first boot when
	// user data names no mark command: today's path on disk, a constant of
	// the program, so the new form of user data leaves fail_mark_cmd out.
	failMarkDir = catalystDir
)

// boot is one run of the first boot against a root folder ("/" on a node).
type boot struct {
	root   string
	values string
	doc    *document // the object the files come from; nil: user data wrote them
	v      Values
	r      Runner
	log    io.Writer
	sleep  func(context.Context, time.Duration) error
	self   string // this program, started again for the work that outlives the boot
	before func(step string) error
	// hostname names this node; its etcd snapshots go to a folder of that
	// name, and the post-back compares it with the
	// region's primary node.
	hostname func() (string, error)
	// stageOwner is the user the staging folder and its entries must
	// belong to: root (0) on a node; a test sets its own user.
	stageOwner uint32
	// blockDevice tells whether a path is a block device and chown gives
	// a file its owner; nil on a node (the system's own), a test sets both.
	blockDevice func(path string) bool
	chown       func(path string, uid, gid int) error
	// memoryFS tells whether an open folder is on a memory file system
	// (tmpfs); nil on a node (the system's own), a test sets it.
	memoryFS func(fd int) (bool, error)
	// sealStage is the seal staging folder, opened once per run by the
	// first check that needs it and closed by the run.
	sealStage  *stageDir
	sealOpened bool

	nodeIP, nodeExternalIP string

	// docBody reads the document from a file or the standard input.
	docBody func() ([]byte, error)
	docSum  string // the sha256 of the document the call named
}

type step struct {
	name string
	run  func(*boot, context.Context) error
}

// steps are the first boot in the order today's template runs them. Each
// one writes a done mark when it ends; a re-run skips the marked ones.
var steps = []step{
	{"render", (*boot).render},
	{"resolver", (*boot).resolver},
	{"prelude", (*boot).prelude},
	{"seal", (*boot).seal},
	{"k3s", (*boot).k3s},
	{"healthz", (*boot).healthz},
	{"kubeconfig", (*boot).kubeconfig},
	{"gateway-api", (*boot).gatewayAPI},
	{"cilium", (*boot).cilium},
	{"provider-id", (*boot).providerID},
	{"flux", (*boot).flux},
	{"seed", (*boot).seed},
	{"variables", (*boot).variables},
	{"crossplane-retry", (*boot).crossplaneRetry},
	{"snapshot-timer", (*boot).snapshotTimer},
	{"cloud-shred", (*boot).cloudShred},
	{"complete", (*boot).complete},
}

func (b *boot) path(p string) string { return filepath.Join(b.root, p) }

func (b *boot) logf(format string, a ...any) {
	_, _ = fmt.Fprintf(b.log, "[firstboot] "+format+"\n", a...)
}

// checkContent refuses a node whose image carries another content version
// than the values were written for, before any step changes anything.
func (b *boot) checkContent(want string) error {
	data, err := os.ReadFile(b.path(contentVersion)) // #nosec G304 -- the image's content version file
	have := strings.TrimSpace(string(data))
	if err != nil {
		have = "missing"
	}
	if have == want {
		return nil
	}
	return fmt.Errorf("node-content mismatch: image=%s want=%s", have, want)
}

// runSteps runs every step not marked done, in order.
func (b *boot) runSteps(ctx context.Context) ([]string, error) {
	var evidence []string
	for _, s := range steps {
		mark := b.path(filepath.Join(doneDir, s.name))
		if _, err := os.Stat(mark); err == nil {
			evidence = append(evidence, s.name+": done before")
			continue
		}
		b.logf("step %s", s.name)
		err := error(nil)
		if b.before != nil {
			err = b.before(s.name)
		}
		if err == nil {
			err = s.run(b, ctx)
		}
		if err != nil {
			return evidence, fmt.Errorf("step %s: %w", s.name, err)
		}
		if err := touch(mark); err != nil {
			return evidence, fmt.Errorf("step %s: mark done: %w", s.name, err)
		}
		evidence = append(evidence, s.name+": done")
	}
	return evidence, nil
}

// fail records a failure under name the way today's template does: through
// the pack's mark command, else as a file of that name.
func (b *boot) fail(ctx context.Context, name string, cause error) error {
	b.logf("FATAL: %s: %v", name, cause)
	b.mark(ctx, name)
	return fmt.Errorf("%s: %w", name, cause)
}

// mark records name through the pack's mark command, else as a file under
// failMarkDir.
func (b *boot) mark(ctx context.Context, name string) {
	if cmd := b.v.Str("fail_mark_cmd"); cmd != "" {
		if _, err := b.script(ctx, "mark", cmd+name, false); err == nil {
			return
		}
	}
	if err := touch(b.path(filepath.Join(failMarkDir, name))); err != nil {
		b.logf("mark %s: %v", name, err)
	}
}

// env is what the pack's shell items see of the boot.
func (b *boot) env() []string {
	env := []string{"KUBECONFIG=" + b.path(k3sKubeconfig)}
	if b.nodeIP != "" {
		env = append(env, "NODE_IP="+b.nodeIP, "NODE_EXTERNAL_IP="+b.nodeExternalIP)
	}
	return env
}

// script runs shell text a pack carries as a value. It goes through a file
// only root reads, so a token inside it never shows in a process list.
func (b *boot) script(ctx context.Context, name, body string, capture bool) ([]byte, error) {
	f := b.path(filepath.Join(runDir, name+".sh"))
	if err := writeFile(f, []byte(body+"\n"), 0o700); err != nil {
		return nil, err
	}
	defer func() { _ = os.Remove(f) }()
	return b.r.Run(ctx, Cmd{Name: "sh", Args: []string{f}, Env: b.env(), Capture: capture})
}

// items joins the shell items of a list value (`- |` blocks) into one text.
func (b *boot) items(key string) (string, error) {
	raw := b.v.Str(key)
	if strings.TrimSpace(raw) == "" {
		return "", nil
	}
	var list []string
	if err := yaml.Unmarshal([]byte(raw), &list); err != nil {
		return "", fmt.Errorf("%s: not a list of shell items: %w", key, err)
	}
	return strings.Join(list, "\n"), nil
}

func (b *boot) kubectl(ctx context.Context, stdin []byte, capture bool, args ...string) ([]byte, error) {
	return b.r.Run(ctx, Cmd{Name: "kubectl", Args: append([]string{"--kubeconfig=" + b.path(k3sKubeconfig)}, args...), Stdin: stdin, Capture: capture})
}

// apply creates or updates what a client-side dry run prints, so a step
// that created an object can run again.
func (b *boot) apply(ctx context.Context, args ...string) error {
	out, err := b.kubectl(ctx, nil, true, append(args, "--dry-run=client", "-o", "yaml")...)
	if err != nil {
		return err
	}
	_, err = b.kubectl(ctx, out, false, "apply", "--server-side", "-f", "-")
	return err
}

// fetch gets a node artifact through the fetcher user data places. fallback is
// the upstream address the fetcher may take the file from while the Sovereign
// consumes from the origin. A machine of an independent Sovereign hands it none:
// its fetcher asks the own registry until that one answers.
func (b *boot) fetch(ctx context.Context, name, tag, dest, fallback string) error {
	if b.v.consumesOwn() {
		_, err := b.r.Run(ctx, Cmd{Name: "sh", Args: []string{b.path(catalystDir + "/oci_fetch"), name, tag, b.path(dest)}})
		return err
	}
	_, err := b.r.Run(ctx, Cmd{Name: "sh", Args: []string{b.path(catalystDir + "/oci_fetch"), name, tag, b.path(dest), fallback}})
	return err
}

// retry runs f up to n times, waiting wait(i) after try i.
func (b *boot) retry(ctx context.Context, n int, wait func(int) time.Duration, f func() error) error {
	var err error
	for i := 1; i <= n; i++ {
		if err = f(); err == nil || i == n {
			break
		}
		if serr := b.sleep(ctx, wait(i)); serr != nil {
			return serr
		}
	}
	return err
}

func every(d time.Duration) func(int) time.Duration { return func(int) time.Duration { return d } }

func (b *boot) render(_ context.Context) error {
	files, err := Render(b.v)
	if err != nil {
		return err
	}
	for _, f := range files {
		if err := writeFile(b.path(f.Path), f.Data, f.Mode); err != nil {
			return err
		}
	}
	return nil
}

func (b *boot) resolver(ctx context.Context) error {
	if _, err := b.r.Run(ctx, Cmd{Name: "systemctl", Args: []string{"is-active", "-q", "systemd-resolved"}}); err != nil {
		b.logf("[resolver] systemd-resolved not active: unchanged")
		return nil
	}
	// The kubelet hands the search domains of /etc/resolv.conf to every Pod, and
	// a Pod then asks the network's servers for each short name with that domain
	// first. So the file holds the network's servers and not the search domain of
	// its DHCP. It is read before the restart, which empties it for a moment.
	const resolved = "/run/systemd/resolve/resolv.conf"
	data, _ := os.ReadFile(b.path(resolved)) // #nosec G304 -- the resolver's own file; a missing file counts zero
	var servers strings.Builder
	n := 0
	for _, l := range strings.Split(string(data), "\n") {
		if strings.HasPrefix(l, "nameserver") {
			servers.WriteString(l + "\n")
			n++
		}
	}
	if err := writeFile(b.path("/etc/systemd/resolved.conf.d/90-no-stub.conf"), []byte("[Resolve]\nDNSStubListener=no\n"), 0o644); err != nil {
		return err
	}
	conf := b.path("/etc/resolv.conf")
	next := b.path("/etc/resolv.new")
	if err := os.Remove(next); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if n > 0 {
		if err := writeFile(next, []byte(servers.String()), 0o644); err != nil {
			return err
		}
	} else if err := os.Symlink(resolved, next); err != nil {
		return err
	}
	if err := os.Rename(next, conf); err != nil {
		return err
	}
	if _, err := b.r.Run(ctx, Cmd{Name: "systemctl", Args: []string{"restart", "systemd-resolved"}}); err != nil {
		return err
	}
	b.logf("[resolver] stub off: %d servers", n)
	return nil
}

func (b *boot) prelude(ctx context.Context) error {
	text, err := b.items("provider_prelude")
	if err != nil || text == "" {
		return err
	}
	if _, err := b.script(ctx, "prelude", text, false); err != nil {
		return b.fail(ctx, "provider-prelude-FAILED", err)
	}
	return nil
}

// nodeIPs runs the pack's address commands once per run.
func (b *boot) nodeIPs(ctx context.Context) error {
	if b.nodeIP != "" {
		return nil
	}
	ask := func(name, key string) (string, error) {
		out, err := b.script(ctx, name, b.v.Str(key), true)
		ip := strings.TrimRight(string(out), "\n")
		if err != nil || ip == "" {
			return "", fmt.Errorf("[k3s] FATAL: no %s", strings.ReplaceAll(name, "-", " "))
		}
		return ip, nil
	}
	ext, err := ask("external-IP", "node_external_ip_cmd")
	if err != nil {
		return err
	}
	ip, err := ask("private-IP", "node_ip_cmd")
	if err != nil {
		return err
	}
	b.nodeIP, b.nodeExternalIP = ip, ext
	return nil
}

func k3sMinor(version string) int {
	parts := strings.Split(strings.TrimPrefix(version, "v"), ".")
	if len(parts) < 2 {
		return 0
	}
	n, err := strconv.Atoi(parts[1])
	if err != nil {
		return 0
	}
	return n
}

// etcdFolder is the line of the object-storage file that names the folder.
var etcdFolder = regexp.MustCompile(`(?m)^etcd-s3-folder: "(.+)"$`)

// snapshotFolder gives this server its own folder in the object store,
// etcd/<region>/<node> (ADR-0071). User data is the same on every server of a
// region and names etcd/<region>. K3s keeps the newest snapshots of its folder,
// whichever server took them: in one shared folder the servers would remove
// each other's. A second run finds the folder in place and changes nothing.
func (b *boot) snapshotFolder() error {
	p := b.path(etcdBackup)
	data, err := os.ReadFile(p) // #nosec G304 -- the object-storage file user data wrote
	if err != nil {
		return err
	}
	m := etcdFolder.FindSubmatchIndex(data)
	if m == nil {
		return fmt.Errorf("%s names no etcd-s3-folder", etcdBackup)
	}
	node, err := b.hostname()
	if err != nil {
		return err
	}
	own := "/" + strings.ToLower(node) // the node name K3s gives a server
	if bytes.HasSuffix(data[m[2]:m[3]], []byte(own)) {
		return nil
	}
	return writeFile(p, slices.Insert(data, m[3], []byte(own)...), 0o600)
}

// ownK3s is where the k3s installer expects a k3s it does not download.
const ownK3s = "/usr/local/bin/k3s"

func (b *boot) k3s(ctx context.Context) error {
	if err := b.snapshotFolder(); err != nil {
		return err
	}
	if err := b.nodeIPs(ctx); err != nil {
		return err
	}
	for _, f := range []string{catalystDir + "/cilium-values.yaml", catalystDir + "/flux-bootstrap.yaml"} {
		p := b.path(f)
		info, err := os.Stat(p)
		if err != nil {
			return err
		}
		data, err := os.ReadFile(p) // #nosec G304 -- a file the render step wrote
		if err != nil {
			return err
		}
		data = bytes.ReplaceAll(data, []byte("NODE_IP_PLACEHOLDER"), []byte(b.nodeIP))
		data = bytes.ReplaceAll(data, []byte("A_/"), []byte("container.apparmor.security.beta.kubernetes.io/"))
		if err := writeFile(p, data, info.Mode().Perm()); err != nil {
			return err
		}
	}
	v, ip, ext := b.v.Str, b.nodeIP, b.nodeExternalIP
	gates := ""
	if k3sMinor(v("k3s_version")) >= 35 {
		g := "ClusterTrustBundle=true,ClusterTrustBundleProjection=true,PodCertificateRequest=true"
		// MutatingAdmissionPolicy: a gate and an API the API server alone reads,
		// for the policy of bp-cilium that keeps a gateway Service free of node
		// ports. Kubernetes serves both from 1.34 on and has them off by default.
		gates = "--kube-apiserver-arg=feature-gates=MutatingAdmissionPolicy=true --kube-apiserver-arg=runtime-config=admissionregistration.k8s.io/v1beta1=true " +
			"--kube-apiserver-arg=feature-gates=" + g + " --kube-apiserver-arg=runtime-config=certificates.k8s.io/v1beta1=true --kube-controller-manager-arg=feature-gates=" + g + " --kube-scheduler-arg=feature-gates=" + g + " --kubelet-arg=feature-gates=" + g + " "
	}
	exec := "server --cluster-init --secrets-encryption --secrets-encryption-provider=secretbox --flannel-backend=none --disable-network-policy --disable-kube-proxy --disable=traefik --disable=servicelb --embedded-registry --disable=local-storage --disable-default-registry-endpoint" +
		" --cluster-cidr=" + v("cluster_cidr") + " --service-cidr=" + v("service_cidr") + " --node-ip=" + ip + " --node-external-ip=" + ext + " --advertise-address=" + ip +
		" --kubelet-arg=max-pods=220 --kubelet-arg=image-gc-high-threshold=70 --kubelet-arg=image-gc-low-threshold=60 --kubelet-arg=minimum-image-ttl-duration=2h" +
		" --tls-san=" + v("sovereign_fqdn") + " --tls-san=" + ip + " --tls-san=" + ext + " --node-label catalyst.openova.io/role=control-plane --node-label openova.io/region=" + v("region_canonical_label") +
		" --agent-token=" + v("k3s_agent_token") + " " + k3sArgs(b.v) + " " + gates + "--write-kubeconfig-mode=0600"
	// The installer's own step for the package k3s-selinux ends the boot on a
	// distribution of the RPM family whose container-selinux is older than the
	// package asks for. No machine of a Sovereign enforces SELinux: a cloud's
	// Ubuntu has none, and machine-prepare refuses an enforcing machine or makes
	// it permissive by its owner's word. So the policy package is never needed.
	env := []string{"INSTALL_K3S_VERSION=" + v("k3s_version"), "K3S_TOKEN=" + v("k3s_server_token"), "INSTALL_K3S_EXEC=" + exec, "INSTALL_K3S_SKIP_SELINUX_RPM=true"}
	if b.v.consumesOwn() {
		env = append(env, "INSTALL_K3S_SKIP_DOWNLOAD=true")
	}
	err := b.retry(ctx, 5, func(i int) time.Duration { return time.Duration(i*10) * time.Second }, func() error {
		if b.v.consumesOwn() {
			if err := b.fetch(ctx, "k3s", strings.ReplaceAll(v("k3s_version"), "+", "-"), ownK3s, ""); err != nil {
				return err
			}
			if _, err := b.r.Run(ctx, Cmd{Name: "chmod", Args: []string{"0755", b.path(ownK3s)}}); err != nil {
				return err
			}
		}
		if err := b.fetch(ctx, "k3s-install", strings.ReplaceAll(v("k3s_version"), "+", "-"), catalystDir+"/k3s-install.sh", "https://get.k3s.io"); err != nil {
			return err
		}
		_, err := b.r.Run(ctx, Cmd{Name: "sh", Args: []string{b.path(catalystDir + "/k3s-install.sh")}, Env: env})
		return err
	})
	if err != nil {
		return b.fail(ctx, "k3s-install-FAILED", fmt.Errorf("install failed after 5 attempts: %w", err))
	}
	return nil
}

func (b *boot) healthz(ctx context.Context) error {
	err := b.retry(ctx, 120, every(5*time.Second), func() error {
		_, err := b.kubectl(ctx, nil, true, "get", "--raw", "/healthz")
		return err
	})
	if err != nil {
		return b.fail(ctx, "apiserver-healthz-FAILED", fmt.Errorf("apiserver never healthy after 120 tries (10m): %w", err))
	}
	return nil
}

// withToken drops the client certificate lines of the node's kubeconfig and
// gives its default user the token instead.
func withToken(kc []byte, token string) ([]byte, error) {
	var keep []string
	for _, l := range strings.Split(string(kc), "\n") {
		if !strings.Contains(l, "client-") {
			keep = append(keep, l)
		}
	}
	var doc map[string]any
	if err := yaml.Unmarshal([]byte(strings.Join(keep, "\n")), &doc); err != nil || doc == nil {
		return nil, fmt.Errorf("node kubeconfig unreadable: %v", err)
	}
	users, _ := doc["users"].([]any)
	found := false
	for _, u := range users {
		if m, ok := u.(map[string]any); ok && m["name"] == "default" {
			m["user"] = map[string]any{"token": token}
			found = true
		}
	}
	if !found {
		doc["users"] = append(users, map[string]any{"name": "default", "user": map[string]any{"token": token}})
	}
	return yaml.Marshal(doc)
}

func (b *boot) kubeconfig(ctx context.Context) error {
	if b.v.Str("deployment_id") == "" || b.v.Str("kubeconfig_bearer_token") == "" || b.v.Str("catalyst_api_url") == "" {
		return nil
	}
	if err := b.nodeIPs(ctx); err != nil {
		return err
	}
	names := []string{"parent-bootstrap"}
	if b.v.Str("sovereign_region_role") != "primary" {
		names = append(names, "handover-peer")
	}
	kcs := map[string][]byte{}
	for _, n := range names {
		var token []byte
		err := b.retry(ctx, 60, every(2*time.Second), func() error {
			if _, err := b.kubectl(ctx, []byte(strings.ReplaceAll(accountManifest, "${NAME}", n)), false, "apply", "-f", "-"); err != nil {
				return err
			}
			out, err := b.kubectl(ctx, nil, true, "-n", "kube-system", "get", "secret", n+"-token", "-o", "jsonpath={.data.token}")
			if err == nil && len(out) == 0 {
				err = errors.New("token not issued yet")
			}
			token = out
			return err
		})
		var kc []byte
		if err == nil {
			token, err = base64.StdEncoding.DecodeString(string(token))
		}
		if err == nil {
			kc, err = os.ReadFile(b.path(k3sKubeconfig)) // #nosec G304 -- the node's own kubeconfig
		}
		if err == nil {
			kc, err = withToken(kc, string(token))
		}
		if err != nil {
			return b.fail(ctx, n+"-FAILED", err)
		}
		kcs[n] = kc
	}
	b.postBack(ctx, kcs["parent-bootstrap"], kcs["handover-peer"])
	return nil
}

func (b *boot) gatewayAPI(ctx context.Context) error {
	err := b.retry(ctx, 5, every(15*time.Second), func() error {
		if err := b.fetch(ctx, "gateway-api-experimental-install", "v1.6.1", catalystDir+"/gwapi.yaml", "https://github.com/kubernetes-sigs/gateway-api/releases/download/v1.6.1/experimental-install.yaml"); err != nil {
			return err
		}
		_, err := b.kubectl(ctx, nil, false, "apply", "--server-side", "-f", b.path(catalystDir+"/gwapi.yaml"))
		return err
	})
	if err != nil {
		return b.fail(ctx, "gwapi-apply-FAILED", err)
	}
	if _, err := b.kubectl(ctx, nil, false, "wait", "--for=condition=Established", "crd/tlsroutes.gateway.networking.k8s.io", "--timeout=60s"); err != nil {
		b.logf("[gwapi] tlsroutes not established yet: %v", err)
	}
	return nil
}

func (b *boot) cilium(ctx context.Context) error {
	env := []string{"KUBECONFIG=" + b.path(k3sKubeconfig)}
	run := func(c Cmd) func() error {
		return func() error { _, err := b.r.Run(ctx, c); return err }
	}
	try := func(f func() error) error { return b.retry(ctx, 5, every(10*time.Second), f) }
	own := b.v.consumesOwn()
	chart := []string{"cilium/cilium", "--version", "1.20.4"}
	if own {
		chart = []string{b.path(catalystDir + "/cilium.tgz")}
	}
	install := append(append([]string{"upgrade", "--install", "cilium"}, chart...), "-n", "kube-system", "-f", b.path(catalystDir+"/cilium-values.yaml"))
	plain, err := b.withoutEncryption(ctx)
	if err != nil {
		return b.fail(ctx, "cilium-bootstrap-FAILED", err)
	}
	if plain {
		install = append(install, "--set", "encryption.enabled=false")
	}
	err = try(func() error {
		if own {
			return b.ownHelm(ctx)
		}
		script, err := b.r.Run(ctx, Cmd{Name: "curl", Args: []string{"-sSL", "https://raw.githubusercontent.com/helm/helm/main/scripts/get-helm-3"}, Capture: true})
		if err != nil {
			return err
		}
		_, err = b.r.Run(ctx, Cmd{Name: "bash", Stdin: script})
		return err
	})
	cmds := []Cmd{
		{Name: "helm", Args: []string{"repo", "add", "cilium", "https://helm.cilium.io/"}, Env: env},
		{Name: "helm", Args: install, Env: env},
		{Name: "kubectl", Args: []string{"--kubeconfig=" + b.path(k3sKubeconfig), "-n", "kube-system", "rollout", "status", "ds/cilium", "--timeout=240s"}},
	}
	if own {
		cmds = cmds[1:]
	}
	for _, c := range cmds {
		if err == nil {
			err = try(run(c))
		}
	}
	if err != nil {
		return b.fail(ctx, "cilium-bootstrap-FAILED", err)
	}
	return nil
}

// ownHelm takes Helm and the chart of the network agent from the Sovereign's
// own registry.
func (b *boot) ownHelm(ctx context.Context) error {
	if err := b.fetch(ctx, "helm", "v3.18.4", catalystDir+"/helm.tgz", ""); err != nil {
		return err
	}
	if _, err := b.r.Run(ctx, Cmd{Name: "tar", Args: []string{"-xzf", b.path(catalystDir + "/helm.tgz"), "-C", b.path("/usr/local/bin"), "--strip-components=1", "linux-amd64/helm"}}); err != nil {
		return err
	}
	return b.fetch(ctx, "cilium-chart", "1.20.4", catalystDir+"/cilium.tgz", "")
}

// ownPullSecret makes the Secret flux-system/ghcr-pull from the login in the
// seed file, before Flux reads the kit: the kit's source in the own registry
// needs it, and the kit, which makes the Secret otherwise, lies behind it. The
// kit never writes an existing one back (its manifest: ssa IfNotPresent), so it
// gets the annotations the kit would give it. The login goes over the standard
// input, never into an argument.
func (b *boot) ownPullSecret(ctx context.Context) error {
	seed, err := os.ReadFile(b.path(catalystDir + "/" + seedName)) // #nosec G304 -- the seed file this boot placed
	if err != nil {
		return err
	}
	for _, line := range strings.Split(string(seed), "\n") {
		if login, ok := strings.CutPrefix(line, loginVariable+"="); ok && login != "" {
			_, err := b.kubectl(ctx, []byte(fmt.Sprintf(ownPullManifest, pullNamespaces, login)), false, "apply", "--server-side", "-f", "-")
			return err
		}
	}
	return fmt.Errorf("%s has no %s line", seedName, loginVariable)
}

// pullNamespaces and ownPullManifest are clusters/_template/bootstrap-secrets/
// ghcr-pull.yaml, with its value in the place of the seed's variable.
const (
	pullNamespaces  = "org-services,catalyst,catalyst-system,gitea,harbor,org-.*,(?!(?:flux-system)$)[a-z][a-z0-9-]*"
	ownPullManifest = `apiVersion: v1
kind: Secret
metadata:
  name: ghcr-pull
  namespace: flux-system
  annotations:
    kustomize.toolkit.fluxcd.io/ssa: IfNotPresent
    reflector.v1.k8s.emberstack.com/reflection-allowed: "true"
    reflector.v1.k8s.emberstack.com/reflection-allowed-namespaces: %[1]q
    reflector.v1.k8s.emberstack.com/reflection-auto-enabled: "true"
    reflector.v1.k8s.emberstack.com/reflection-auto-namespaces: %[1]q
type: kubernetes.io/dockerconfigjson
data:
  .dockerconfigjson: %[2]q
`
)

// ciliumMachineValues is the ConfigMap the kit's release bp-cilium reads its
// optional values from. The pack of a given machine leaves it out of Git,
// because its one value is a fact of the machine's kernel, as the entries of
// sovereign-variables are facts of the installation.
const ciliumMachineValues = `apiVersion: v1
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
        enabled: false
`

// withoutEncryption tells whether the network agent must run without the
// encryption between nodes: only on a machine its owner gave whose kernel has
// no module for it. That machine is the whole cluster, so no traffic between
// nodes exists. On every other node the agent keeps it, and a kernel without
// the module fails there as before.
func (b *boot) withoutEncryption(ctx context.Context) (bool, error) {
	given, err := b.givenMachine()
	if err != nil || !given {
		return false, err
	}
	if _, err := b.r.Run(ctx, Cmd{Name: "modprobe", Args: []string{"-n", "-q", "wireguard"}}); err == nil {
		return false, nil
	}
	b.logf("[cilium] this kernel has no wireguard module: one machine, no traffic between nodes, encryption off")
	return true, nil
}

// providerID runs the pack's provider-ID items; like today they are best effort.
func (b *boot) providerID(ctx context.Context) error {
	text, err := b.items("provider_id_cmd")
	if err != nil || text == "" {
		return err
	}
	if err := b.nodeIPs(ctx); err != nil {
		return err
	}
	if _, err := b.script(ctx, "provider-id", text, false); err != nil {
		b.logf("[provider-id] %v", err)
	}
	return nil
}

func (b *boot) flux(ctx context.Context) error {
	for n := 0; ; {
		if _, err := b.kubectl(ctx, nil, true, "get", "crd", "helmreleases.helm.toolkit.fluxcd.io"); err == nil {
			break
		}
		n++
		if n > 10 {
			return b.fail(ctx, "flux-install-FAILED", errors.New("flux CRDs missing after 10 tries"))
		}
		if err := b.fetch(ctx, "flux-install", "v2.8.8", catalystDir+"/flux.yaml", "https://github.com/fluxcd/flux2/releases/download/v2.8.8/install.yaml"); err == nil {
			_, _ = b.kubectl(ctx, nil, false, "apply", "-f", b.path(catalystDir+"/flux.yaml"))
		}
		if err := b.sleep(ctx, time.Duration(n*10)*time.Second); err != nil {
			return err
		}
	}
	_, _ = b.kubectl(ctx, nil, false, "-n", "flux-system", "delete", "networkpolicy", "allow-egress", "allow-scraping", "allow-webhooks", "--ignore-not-found")
	_, _ = b.kubectl(ctx, nil, false, "-n", "flux-system", "delete", "deployment,service,serviceaccount", "source-watcher", "--ignore-not-found")
	err := b.retry(ctx, 2, every(0), func() error {
		_, err := b.kubectl(ctx, nil, false, "-n", "flux-system", "wait", "--for=condition=Available", "--timeout=300s", "deployment", "--all")
		return err
	})
	if err != nil {
		return b.fail(ctx, "flux-wait-FAILED", err)
	}
	return nil
}

// seedSecrets are the files user data placed that the seed step removes.
var seedSecrets = []string{"cloud-credentials-secret.yaml", "bootstrap-seed.env", "k3s-join.yaml"}

func (b *boot) seed(ctx context.Context) error {
	dir := b.path(catalystDir)
	err := b.apply(ctx, "create", "namespace", "catalyst-system")
	if err == nil {
		_, err = b.kubectl(ctx, nil, false, "apply", "--server-side", "-f", filepath.Join(dir, "sovereign-seal-profile.yaml"),
			"-f", filepath.Join(dir, "cloud-credentials-secret.yaml"), "-f", filepath.Join(dir, "k3s-join.yaml"))
	}
	if err == nil {
		err = b.apply(ctx, "-n", "flux-system", "create", "secret", "generic", "bootstrap-seed", "--from-env-file="+filepath.Join(dir, "bootstrap-seed.env"))
	}
	if err == nil && b.v.consumesOwn() {
		err = b.ownPullSecret(ctx)
	}
	if err != nil {
		return b.fail(ctx, "seed-apply-FAILED", err)
	}
	for _, f := range seedSecrets {
		if err := shred(filepath.Join(dir, f)); err != nil {
			return err
		}
	}
	return nil
}

// releaseKey reads RELEASE_PUBLIC_KEY_B64 from variables.env, decoded.
func releaseKey(env []byte) ([]byte, error) {
	var b64 string
	for _, l := range strings.Split(string(env), "\n") {
		if v, ok := strings.CutPrefix(l, "RELEASE_PUBLIC_KEY_B64="); ok {
			b64 += v
		}
	}
	return base64.StdEncoding.DecodeString(b64)
}

func (b *boot) variables(ctx context.Context) error {
	dir := b.path(catalystDir)
	if b.v.Str("crossplane_provider_yaml") != "" {
		_, _ = b.kubectl(ctx, nil, false, "apply", "-f", filepath.Join(dir, "crossplane-provider.yaml"))
	}
	envFile := filepath.Join(dir, "variables.env")
	keyFile := b.path(filepath.Join(runDir, "cosign.pub"))
	defer func() { _ = os.Remove(keyFile) }()
	err := b.apply(ctx, "-n", "flux-system", "create", "cm", "sovereign-variables", "--from-env-file="+envFile)
	var env, key []byte
	if err == nil {
		env, err = os.ReadFile(envFile) // #nosec G304 -- the file the render step wrote
	}
	if err == nil {
		key, err = releaseKey(env)
	}
	if err == nil {
		err = writeFile(keyFile, key, 0o600)
	}
	if err == nil {
		err = b.apply(ctx, "-n", "flux-system", "create", "secret", "generic", "release-signing-key", "--from-file=cosign.pub="+keyFile)
	}
	// Before Flux knows its source, so that the first installation of the kit's
	// network release already finds it.
	plain := false
	if err == nil {
		plain, err = b.withoutEncryption(ctx)
	}
	if err == nil && plain {
		_, err = b.kubectl(ctx, []byte(ciliumMachineValues), false, "apply", "-f", "-")
	}
	if err == nil {
		_, err = b.kubectl(ctx, nil, false, "apply", "-f", filepath.Join(dir, "flux-bootstrap.yaml"))
	}
	if err != nil {
		return b.fail(ctx, "flux-bootstrap-FAILED", err)
	}
	return shred(filepath.Join(dir, "flux-bootstrap.yaml"))
}

// crossplaneRetry keeps applying the provider for 30 minutes, as today,
// in a process that outlives the boot.
func (b *boot) crossplaneRetry(_ context.Context) error {
	if b.v.Str("crossplane_provider_yaml") == "" {
		return nil
	}
	return b.r.Start(Cmd{Name: b.self, Args: []string{"firstboot", "retry-apply", "--root=" + b.root,
		"--file=" + b.path(catalystDir+"/crossplane-provider.yaml"), "--for=30m", "--every=30s"}})
}

// snapshotTimer starts the timer that uploads a snapshot k3s could not and
// cleans up after servers that are gone (ADR-0071, amendment). The shell form
// has no program on the node to run; there the Job etcd-snapshot-key places
// both. A server without the timer is a whole server whose region is tidied by
// another one, so a failure is logged and never the boot's.
func (b *boot) snapshotTimer(ctx context.Context) error {
	err := func() error {
		node, err := b.hostname()
		if err != nil {
			return err
		}
		for p, text := range etcdsnapshotkey.Units(b.self, strings.ToLower(node)) {
			if err := writeFile(b.path(p), []byte(text), 0o644); err != nil {
				return err
			}
		}
		_, err = b.r.Run(ctx, Cmd{Name: "systemctl", Args: []string{"enable", "--now", etcdsnapshotkey.TimerUnit}})
		return err
	}()
	if err != nil {
		b.logf("the timer of the etcd snapshots is not started: %v", err)
	}
	return nil
}

// cloudShred removes the user data cloud-init keeps, as today's
// `find /var/lib/cloud -maxdepth 3` does, and switches cloud-init off.
func (b *boot) cloudShred(_ context.Context) error {
	// A machine its owner gave got nothing from cloud-init for this boot: its
	// user data and its cloud-init are the owner's.
	if given, err := b.givenMachine(); err != nil || given {
		return err
	}
	base := b.path("/var/lib/cloud")
	err := filepath.WalkDir(base, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			return err
		}
		rel, _ := filepath.Rel(base, p)
		depth := len(strings.Split(rel, string(filepath.Separator)))
		if d.IsDir() {
			if rel != "." && depth >= 3 {
				return filepath.SkipDir
			}
			return nil
		}
		name := d.Name()
		if d.Type().IsRegular() && (name == "obj.pkl" || name == "cloud-config.txt" || strings.HasPrefix(name, "user-data")) {
			return shred(p)
		}
		return nil
	})
	if err != nil {
		return err
	}
	return touch(b.path("/etc/cloud/cloud-init.disabled"))
}

func (b *boot) complete(ctx context.Context) error {
	if err := touch(b.path(failMarkDir + "/cloud-init-complete")); err != nil {
		return err
	}
	if cmd := b.v.Str("fail_mark_cmd"); cmd != "" {
		if _, err := b.script(ctx, "mark", cmd+"cloud-init-complete", false); err != nil {
			b.logf("mark cloud-init-complete: %v", err)
		}
	}
	// Marked before the values go, so a re-run after this point stops at
	// "already complete" instead of missing its values.
	if err := touch(b.path(doneDir + "/complete")); err != nil {
		return err
	}
	return shred(b.values)
}
