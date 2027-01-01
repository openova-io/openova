package main

import (
	"context"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"slices"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/openova-io/openova/core/controllers/pkg/upstream"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/jobauth"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/provisioner"
)

// SOV-810: main's first action, startProcess, wires the reader of this
// parent's own variables document (flux-system/sovereign-variables) right
// after configureProcess, over the one shared in-cluster client, and exits
// when it cannot: the process never runs as a parent whose document cannot be
// read.
func TestOwnVariablesIsWired(t *testing.T) {
	old := provisioner.OwnVariables
	t.Cleanup(func() { provisioner.OwnVariables = old })

	t.Run("main calls startProcess, which wires it after configureProcess and exits on an error", func(t *testing.T) {
		if calls, _ := funcStatements(t, "main"); !slices.Contains(calls, "startProcess") {
			t.Fatalf("main calls %v; want startProcess", calls)
		}
		if calls, _ := funcStatements(t, "configureProcess"); !slices.Contains(calls, "disableWatchListClient") {
			t.Fatalf("configureProcess calls %v; want disableWatchListClient before any client is built", calls)
		}
		calls, exits := funcStatements(t, "startProcess")
		configured, wired := -1, -1
		for i, c := range calls {
			switch c {
			case "configureProcess":
				configured = i
			case "provisioner.WireOwnVariablesFrom(jobauth.InCluster)":
				wired = i
			}
		}
		if configured < 0 || wired < 0 || wired < configured {
			t.Fatalf("startProcess calls %v; want configureProcess, then provisioner.WireOwnVariablesFrom(jobauth.InCluster)", calls)
		}
		if !exits {
			t.Error("startProcess does not call os.Exit when provisioner.WireOwnVariablesFrom fails")
		}
	})

	var typedNil *fake.Clientset
	refused := map[string]func() (kubernetes.Interface, error){
		"no builder":  nil,
		"a typed nil": func() (kubernetes.Interface, error) { return typedNil, nil },
		"a nil client": func() (kubernetes.Interface, error) {
			return nil, nil
		},
		"a builder error": func() (kubernetes.Interface, error) {
			return nil, errors.New("unable to load in-cluster configuration")
		},
		"jobauth.InCluster out of a cluster": jobauth.InCluster,
	}
	for name, newClient := range refused {
		t.Run("refused: "+name, func(t *testing.T) {
			t.Setenv("KUBERNETES_SERVICE_HOST", "")
			t.Setenv("KUBERNETES_SERVICE_PORT", "")
			provisioner.OwnVariables = func(context.Context) (upstream.Variables, bool, error) {
				return upstream.Variables{}, false, nil
			}
			err := provisioner.WireOwnVariablesFrom(newClient)
			if !errors.Is(err, provisioner.ErrOwnVariablesNotWired) {
				t.Fatalf("WireOwnVariablesFrom: %v; want ErrOwnVariablesNotWired", err)
			}
			if !strings.Contains(err.Error(), "flux-system/sovereign-variables") {
				t.Errorf("WireOwnVariablesFrom: %q does not name the ConfigMap flux-system/sovereign-variables", err)
			}
			if provisioner.OwnVariables != nil {
				t.Error("a refused wiring left a reader in place")
			}
			if _, _, err := provisioner.ReadParentDocument(context.Background()); !errors.Is(err, provisioner.ErrOwnVariablesNotWired) {
				t.Errorf("ReadParentDocument after a refused wiring: %v; want ErrOwnVariablesNotWired", err)
			}
		})
	}

	t.Run("a client of its own cluster reads the document once per read", func(t *testing.T) {
		cs := fake.NewClientset(&corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Namespace: "flux-system", Name: "sovereign-variables"},
			Data:       mothershipDocument(),
		})
		gets := 0
		cs.PrependReactor("get", "configmaps", func(k8stesting.Action) (bool, runtime.Object, error) {
			gets++
			return false, nil, nil
		})
		if err := provisioner.WireOwnVariablesFrom(func() (kubernetes.Interface, error) { return cs, nil }); err != nil {
			t.Fatalf("WireOwnVariablesFrom: %v", err)
		}
		if provisioner.OwnVariables == nil {
			t.Fatal("a wired process has no reader")
		}
		if gets != 0 {
			t.Errorf("wiring read the ConfigMap %d times; want none before a read", gets)
		}
		own, found, err := provisioner.ReadParentDocument(context.Background())
		if err != nil || !found || own.Mode != "mothership" || own.LocalRegistryHost != "registry.t07.omani.works" {
			t.Fatalf("ReadParentDocument: %+v, found %v, %v; want the mothership document", own, found, err)
		}
		if gets != 1 {
			t.Errorf("one read got the ConfigMap %d times; want 1", gets)
		}
	})
}

// mothershipDocument is a whole variables document of a mothership, the one a
// parent served by t06 holds after its cutover was not yet run: the schema of
// upstream.FromMap refuses a ConfigMap with SOVEREIGN_MODE alone.
func mothershipDocument() map[string]string {
	v := upstream.Served("t06.omani.works", upstream.Variables{
		LocalRegistryHost: "registry.t06.omani.works", PathCharts: "openova-io", PathRelease: "openova-io/release",
		PathProviderPacks: "openova-io/provider-packs", PathXpkg: "proxy-xpkg", PathTofuProviders: "openova-io/tofu-providers-2",
		PathNodeArtifacts: "node-artifacts", ProxyProjects: map[string]string{"ghcr.io": "proxy-ghcr"},
		ReleaseChannel: "stable", ReleasePublicKeyB64: upstream.ReleasePublicKeyB64(),
	})
	v.Mode, v.LocalRegistryHost, v.K3sVersion = "mothership", "registry.t07.omani.works", "v1.33.1+k3s1"
	v.MailMode, v.CloudCredentialMode = "local", "supplied"
	return v.ToMap()
}

// funcStatements returns, in order, the calls the function name of main.go
// makes as statements or as the init of an if, written as source
// ("configureProcess", "provisioner.WireOwnVariablesFrom(jobauth.InCluster)"),
// and whether the if whose init wires the reader calls os.Exit in its body.
func funcStatements(t *testing.T, name string) ([]string, bool) {
	t.Helper()
	file, err := parser.ParseFile(token.NewFileSet(), "main.go", nil, 0)
	if err != nil {
		t.Fatalf("parse main.go: %v", err)
	}
	var fn *ast.FuncDecl
	for _, d := range file.Decls {
		if f, ok := d.(*ast.FuncDecl); ok && f.Recv == nil && f.Name.Name == name {
			fn = f
		}
	}
	if fn == nil {
		t.Fatalf("main.go has no func %s", name)
	}
	var calls []string
	exits := false
	for _, st := range fn.Body.List {
		switch s := st.(type) {
		case *ast.ExprStmt:
			if c, ok := s.X.(*ast.CallExpr); ok {
				calls = append(calls, callName(c, false))
			}
		case *ast.IfStmt:
			as, ok := s.Init.(*ast.AssignStmt)
			if !ok || len(as.Rhs) != 1 {
				continue
			}
			c, ok := as.Rhs[0].(*ast.CallExpr)
			if !ok {
				continue
			}
			name := callName(c, true)
			calls = append(calls, name)
			if name != "provisioner.WireOwnVariablesFrom(jobauth.InCluster)" {
				continue
			}
			ast.Inspect(s.Body, func(n ast.Node) bool {
				if e, ok := n.(*ast.CallExpr); ok && callName(e, false) == "os.Exit" {
					exits = true
				}
				return true
			})
		}
	}
	return calls, exits
}

// callName writes the function a call names (pkg.Func or Func) and, with
// args, its selector arguments in parentheses.
func callName(c *ast.CallExpr, args bool) string {
	name := exprName(c.Fun)
	if !args {
		return name
	}
	parts := make([]string, 0, len(c.Args))
	for _, a := range c.Args {
		parts = append(parts, exprName(a))
	}
	return name + "(" + strings.Join(parts, ", ") + ")"
}

func exprName(e ast.Expr) string {
	switch x := e.(type) {
	case *ast.Ident:
		return x.Name
	case *ast.SelectorExpr:
		return exprName(x.X) + "." + x.Sel.Name
	}
	return "?"
}
