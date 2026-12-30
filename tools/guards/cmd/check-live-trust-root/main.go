// Command check-live-trust-root reads the trust root of a running cluster and fails unless
// it is migrated: every k3s server encrypts the Secrets it keeps in etcd, the Secrets that
// held the Shamir unseal key and the root token of OpenBao are gone, and every OpenBao
// server runs 2.7.x, initialised and unsealed by a seal that is not Shamir.
//
//	check-live-trust-root [-kubectl kubectl] [-namespace openbao] [-node-exec command [-node-exec-quote]] <kubeconfig> [context ...]
//
// It checks the current context of the kubeconfig, or each context named, one per region.
// With -node-exec it also runs k3s secrets-encrypt status on every server, through
// <command> <node name> k3s secrets-encrypt status (for example -node-exec "ssh -l root"
// -node-exec-quote). It only reads: it never writes to the cluster.
//
// Exit status: 0 when every check of every context passes, 1 when one fails or cannot be
// read (a value that cannot be read is unknown, never absent), 2 on a usage error. It is the
// last step of cmd/sec-migrate-existing-sovereign and the acceptance of the runbook
// docs/RUNBOOKS.md, "Trust-root migration of an existing cluster".
package main

import (
	"flag"
	"fmt"
	"io"
	"os"

	"github.com/openova-io/openova/tools/guards/internal/trustroot"
)

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr, trustroot.Exec))
}

func run(args []string, stdout, stderr io.Writer, runner trustroot.Runner) int {
	fs := flag.NewFlagSet("check-live-trust-root", flag.ContinueOnError)
	fs.SetOutput(stderr)
	kubectl := fs.String("kubectl", "kubectl", "kubectl program")
	ns := fs.String("namespace", "openbao", "namespace of the OpenBao StatefulSet")
	nodeExec := fs.String("node-exec", "", "command (split at spaces) run as <command> <node> <argv...> to read k3s secrets-encrypt status on each server")
	quote := fs.Bool("node-exec-quote", false, "pass argv to the node-exec command as one shell-quoted word, as ssh needs")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() < 1 {
		_, _ = fmt.Fprintln(stderr, "usage: check-live-trust-root [-kubectl kubectl] [-namespace openbao] [-node-exec command [-node-exec-quote]] <kubeconfig> [context ...]")
		return 2
	}
	contexts := fs.Args()[1:]
	if len(contexts) == 0 {
		contexts = []string{""}
	}
	node := trustroot.NodeFlag(runner, *nodeExec, *quote)
	failed := 0
	for _, c := range contexts {
		name := c
		if name == "" {
			name = "current context"
		}
		k := trustroot.Kube{Run: runner, Kubectl: *kubectl, Kubeconfig: fs.Arg(0), Context: c}
		for _, r := range trustroot.Check(k, *ns, node) {
			if r.Err != nil {
				failed++
				_, _ = fmt.Fprintf(stdout, "FAIL %s: %s: %v\n", name, r.Name, r.Err)
				continue
			}
			_, _ = fmt.Fprintf(stdout, "PASS %s: %s\n", name, r.Name)
		}
	}
	if failed > 0 {
		_, _ = fmt.Fprintf(stdout, "check-live-trust-root: %d check(s) failed\n", failed)
		return 1
	}
	_, _ = fmt.Fprintln(stdout, "check-live-trust-root: the trust root is migrated")
	return 0
}
