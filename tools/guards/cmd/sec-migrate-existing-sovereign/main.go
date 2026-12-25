// Command sec-migrate-existing-sovereign moves the trust root of a cluster that was
// provisioned before the trust-root changes, one region per run, in place:
//
//  1. backup: an OpenBao raft snapshot and a k3s etcd snapshot, copied to the work
//     directory and read back;
//  2. policy: the policy of the OpenBao config job, which the new chart's initialize block
//     writes only into an empty store;
//  3. etcd encryption of Secrets with the secretbox provider, and a key rotation;
//  4. new server and agent join values;
//  5. the static seal key on the control-plane nodes, OpenBao 2.7 with a seal migration,
//     a new recovery key, and the Secrets of the old trust root deleted;
//  6. the new values imported into the tofu state, then the local copies shredded;
//  7. the Keycloak client-secret salt;
//  8. the check of check-live-trust-root, and every ExternalSecret synced.
//
// Every step records its progress in the work directory; a run that stops at a failure
// goes on from there when it runs again. Exit status 3 is a pause that waits for the
// sovereign-admin (a chart delivery, a sign-on check); the message says what to do. The procedure
// and its rollback are in docs/RUNBOOKS.md, "Trust-root migration of an existing cluster".
package main

import (
	"bufio"
	"crypto/rand"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/openova-io/openova/tools/guards/internal/trustroot"
)

const usage = `usage: sec-migrate-existing-sovereign -kubeconfig file -region name -workdir dir -node-exec command
       -tofu-dir dir -policy-file file -recovery-pgp-key file [flags]`

func main() {
	os.Exit(run(os.Args[1:], os.Stderr, newDeps(os.Stdout)))
}

// newDeps wires the real world: the commands, the port-forward, the clock and the random
// source of the operating system.
func newDeps(out io.Writer) deps {
	return deps{
		run:     trustroot.Exec,
		forward: portForward,
		sleep:   time.Sleep,
		now:     time.Now,
		rand:    rand.Reader,
		hc:      &http.Client{Timeout: 10 * time.Minute},
		out:     out,
		notify: func(c chan<- os.Signal) func() {
			signal.Notify(c, os.Interrupt, syscall.SIGTERM)
			return func() { signal.Stop(c) }
		},
		exit: os.Exit,
	}
}

func run(args []string, stderr io.Writer, d deps) int {
	fs := flag.NewFlagSet("sec-migrate-existing-sovereign", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var c config
	fs.StringVar(&c.kubeconfig, "kubeconfig", "", "kubeconfig of the cluster (required)")
	fs.StringVar(&c.context, "context", "", "context of the region in the kubeconfig")
	fs.StringVar(&c.region, "region", "", "region name, as in the keys of the tofu state (required)")
	fs.StringVar(&c.workdir, "workdir", "", "work directory, mode 0700, on the sovereign-admin's machine (required)")
	fs.StringVar(&c.ns, "namespace", "openbao", "namespace of OpenBao")
	fs.StringVar(&c.nodeExec, "node-exec", "", `command that runs argv as root on a node named as its next argument, e.g. "ssh -l root" (required)`)
	fs.BoolVar(&c.nodeQuote, "node-exec-quote", false, "join argv into one shell-quoted word (for ssh)")
	fs.StringVar(&c.kubectl, "kubectl", "kubectl", "kubectl binary")
	fs.StringVar(&c.tofu, "tofu", "tofu", "tofu binary")
	fs.StringVar(&c.tofuDir, "tofu-dir", "", "tofu working directory of the cluster, initialised with the new module (required)")
	fs.StringVar(&c.policyFile, "policy-file", "", "the policy openbao-config-admin: the rendered seal-config ConfigMap of the chart, or its HCL (required)")
	fs.StringVar(&c.pgpKey, "recovery-pgp-key", "", "file with the sovereign-admin's OpenPGP public key, binary in base64, to encrypt the new recovery key to (required)")
	fs.StringVar(&c.kvMount, "kv-mount", "secret", "KV version 2 mount whose key set must survive")
	fs.StringVar(&c.saltSecret, "salt-secret", "bootstrap-seed", "Secret from which the Keycloak release reads KEYCLOAK_CLIENT_SECRET_SALT")
	fs.StringVar(&c.saltNS, "salt-namespace", "flux-system", "namespace of the salt Secret and the Keycloak release")
	fs.StringVar(&c.keycloakRelease, "keycloak-release", "bp-keycloak", "HelmRelease of Keycloak")
	fs.BoolVar(&c.finalRegion, "final-region", false, "the last region of the cluster: import the salt into the tofu state and shred it")
	fs.BoolVar(&c.signOnVerified, "sign-on-verified", false, "the sovereign-admin signed on through every Keycloak client after the salt step")
	fs.BoolVar(&c.signOnFailed, "sign-on-failed", false, "a sign-on failed after the salt step: put the salt before it back")
	fs.StringVar(&c.tokenTTL, "token-ttl", "24h", "lifetime of the migration's OpenBao token")
	fs.IntVar(&c.sealGeneration, "seal-key-generation", 1, "seal_key_generation of the tofu module")
	fs.DurationVar(&c.wait, "wait", 15*time.Minute, "longest wait for one condition")
	fs.StringVar(&c.serverAddr, "server-token-address", `random_password.k3s_server_token["{region}"]`, "tofu address of the server join value")
	fs.StringVar(&c.agentAddr, "agent-token-address", `random_password.k3s_agent_token["{region}"]`, "tofu address of the agent join value")
	fs.StringVar(&c.sealAddr, "seal-key-address", `module.seal.random_bytes.seal["{region}"]`, "tofu address of the seal key")
	fs.StringVar(&c.saltAddr, "salt-address", "random_password.keycloak_client_secret_salt", "tofu address of the Keycloak salt")
	dry := fs.Bool("dry-run", false, "read the work directory and the cluster, say what a run would do, and write nothing")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	var missing []string
	for _, f := range []struct{ name, v string }{
		{"kubeconfig", c.kubeconfig}, {"region", c.region}, {"workdir", c.workdir}, {"node-exec", c.nodeExec},
		{"tofu-dir", c.tofuDir}, {"policy-file", c.policyFile}, {"recovery-pgp-key", c.pgpKey},
	} {
		if strings.TrimSpace(f.v) == "" {
			missing = append(missing, "-"+f.name)
		}
	}
	if fs.NArg() > 0 {
		_, _ = fmt.Fprintf(stderr, "unexpected arguments: %s\n", strings.Join(fs.Args(), " "))
		return 2
	}
	if len(missing) > 0 {
		_, _ = fmt.Fprintf(stderr, "missing %s\n%s\n", strings.Join(missing, ", "), usage)
		return 2
	}
	if !regexp.MustCompile(`^[a-z0-9][a-z0-9-]*$`).MatchString(c.region) {
		_, _ = fmt.Fprintf(stderr, "region %q is not a region name\n", c.region)
		return 2
	}
	if c.sealGeneration < 1 || c.wait <= 0 {
		_, _ = fmt.Fprintln(stderr, "-seal-key-generation must be 1 or more and -wait positive")
		return 2
	}
	if c.signOnVerified && c.signOnFailed {
		_, _ = fmt.Fprintln(stderr, "-sign-on-verified and -sign-on-failed exclude each other")
		return 2
	}
	m := &migration{
		cfg:  c,
		d:    d,
		k:    trustroot.Kube{Run: d.run, Kubectl: c.kubectl, Kubeconfig: c.kubeconfig, Context: c.context},
		node: *trustroot.NodeFlag(d.run, c.nodeExec, c.nodeQuote),
	}
	if _, err := m.pgpKey(); err != nil {
		_, _ = fmt.Fprintln(stderr, err)
		return 2
	}
	if *dry {
		if err := m.dryRun(); err != nil {
			_, _ = fmt.Fprintf(stderr, "dry run: %s\n", m.redact(err.Error()))
			return 1
		}
		return 0
	}
	release, err := m.open()
	if err != nil {
		_, _ = fmt.Fprintln(stderr, m.redact(err.Error()))
		return 1
	}
	// A run ended by SIGINT or SIGTERM gives its lock back before the process ends: the
	// state on disk holds the last step that finished, and the next run goes on from there.
	sig, done := make(chan os.Signal, 1), make(chan struct{})
	stop := d.notify(sig)
	go func() {
		select {
		case s := <-sig:
			release()
			_, _ = fmt.Fprintf(stderr, "interrupted by %s: the lock is released; the next run goes on from the last step that finished\n", s)
			d.exit(130)
		case <-done:
		}
	}()
	defer func() {
		close(done)
		stop()
		release()
	}()
	err = m.migrate()
	var p *pause
	switch {
	case err == nil:
		return 0
	case errors.As(err, &p):
		_, _ = fmt.Fprintf(stderr, "paused: %s\n", m.redact(p.msg))
		return 3
	default:
		_, _ = fmt.Fprintf(stderr, "stopped: %s\nthe next run goes on from the step that failed; to roll back, restore the snapshots of step 1 (docs/RUNBOOKS.md)\n", m.redact(err.Error()))
		return 1
	}
}

// portForward forwards a free local port to port of pod and returns its local host:port.
func portForward(k trustroot.Kube, ns, pod string, port int) (string, func(), error) {
	argv := k.Argv("-n", ns, "port-forward", "pod/"+pod, ":"+strconv.Itoa(port))
	cmd := exec.Command(argv[0], argv[1:]...) // #nosec G204 -- kubectl and its arguments come from the sovereign-admin's flags
	out, err := cmd.StdoutPipe()
	if err != nil {
		return "", nil, err
	}
	var errb strings.Builder
	cmd.Stderr = &errb
	if err := cmd.Start(); err != nil {
		return "", nil, err
	}
	stop := func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	}
	found := make(chan string, 1)
	go func() {
		sc := bufio.NewScanner(out)
		re := regexp.MustCompile(`Forwarding from 127\.0\.0\.1:(\d+)`)
		sent := false
		for sc.Scan() {
			if mm := re.FindStringSubmatch(sc.Text()); mm != nil && !sent {
				found <- mm[1]
				sent = true
			}
		}
		if !sent {
			close(found)
		}
	}()
	select {
	case port, ok := <-found:
		if !ok {
			stop()
			return "", nil, fmt.Errorf("port-forward to %s/%s ended: %s", ns, pod, strings.TrimSpace(errb.String()))
		}
		return "127.0.0.1:" + port, stop, nil
	case <-time.After(30 * time.Second):
		stop()
		return "", nil, fmt.Errorf("port-forward to %s/%s did not start within 30s", ns, pod)
	}
}
