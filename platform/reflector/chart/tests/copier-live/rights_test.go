package copierlive

// L5 (SOV-737): the copier under the role and the admission rules that the
// chart renders. run.sh lays them into rights.yaml; every test of this package
// runs under them.

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
)

const copierAccount = "system:serviceaccount:reflector:reflector"

// giveRights applies rights.yaml and waits until its rules judge.
func giveRights() error {
	text, err := os.ReadFile("rights.yaml")
	if err != nil {
		return err
	}
	user, err := environment.AddUser(envtest.User{Name: "installer", Groups: []string{"system:masters"}}, nil)
	if err != nil {
		return err
	}
	config, err := user.KubeConfig()
	if err != nil {
		return err
	}
	dir, err := os.MkdirTemp("", "rights")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(dir) }()
	kubeconfig := filepath.Join(dir, "kubeconfig")
	if err := os.WriteFile(kubeconfig, config, 0o600); err != nil {
		return err
	}
	cmd := exec.Command("kubectl", "--kubeconfig", kubeconfig, "apply", "-f", "-")
	cmd.Stdin = strings.NewReader(string(text))
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("%w: %s", err, out)
	}
	if !strings.Contains(string(text), "ValidatingAdmissionPolicy") {
		return nil
	}
	as := rest.CopyConfig(restConfig)
	as.Impersonate = rest.ImpersonationConfig{UserName: copierAccount, Groups: []string{"system:authenticated"}}
	unmarked := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "unmarked"}}
	judged := eventually(60*time.Second, func() bool {
		_, err := kubernetes.NewForConfigOrDie(as).CoreV1().Secrets("default").Create(context.Background(), unmarked,
			metav1.CreateOptions{DryRun: []string{metav1.DryRunAll}})
		return err != nil && strings.Contains(err.Error(), "copier-own-copies")
	})
	if !judged {
		return errors.New("the rule copier-own-copies does not judge after a minute")
	}
	return nil
}

func TestL5TheCopierWritesOnlyItsOwnCopies(t *testing.T) {
	const value, changed, theirs = "l5-marker-value", "l5-marker-changed", "l5-marker-of-another-program"
	from, to, taken, shut := home+"-l5", "l5-to", "l5-taken", "l5-shut"
	for _, ns := range []string{from, to, taken, shut} {
		makeNamespace(t, ns)
	}
	claim := map[string]string{prefix + "reflects": from + "/l5-login"}
	// Another program's Secrets: one has the copy's name, one claims to be a
	// copy but has content. And an empty declared copy.
	putSecret(t, taken, "l5-login", theirs, map[string]string{"made-by": "another-program"})
	putSecret(t, taken, "l5-claimed", theirs, claim)
	putSecret(t, taken, "l5-declared", "", claim)
	putSecret(t, from, "l5-login", value, auto(to+","+taken))
	putSecret(t, from, "l5-stays", "one", auto(to))

	p, apiURL := newProxy(t)
	out := startCopier(t, apiURL, "ES_Serilog__MinimumLevel__Default=Verbose")
	untouched := func(after string, names ...string) {
		t.Helper()
		for _, name := range names {
			ns, name, _ := strings.Cut(name, "/")
			s, err := direct.CoreV1().Secrets(ns).Get(context.Background(), name, metav1.GetOptions{})
			if err != nil {
				t.Errorf("after %s: %s/%s: %v", after, ns, name, err)
			} else if string(s.Data["v"]) != theirs || s.Annotations[prefix+"auto-reflects"] != "" {
				t.Errorf("after %s: %s/%s was written over", after, ns, name)
			}
		}
	}
	says := func(what string) func() bool {
		return func() bool { return strings.Contains(out.tail(1<<30), what) }
	}
	within(t, 60*time.Second, "the copier runs and fills its copies", func() bool {
		return holds(to, "l5-login", value) && holds(to, "l5-stays", "one") && holds(taken, "l5-declared", value)
	})
	within(t, atOnce, "the copier is refused l5-taken/l5-claimed", says(taken+"/l5-claimed is not a copy"))
	untouched("the first listing", taken+"/l5-login", taken+"/l5-claimed")

	// The name is taken between the copier's listing and its creation.
	p.set(func() { p.slow = 3 * time.Second })
	putSecret(t, from, "l5-race", value, auto(taken))
	time.Sleep(time.Second)
	putSecret(t, taken, "l5-race", theirs, map[string]string{"made-by": "another-program"})
	within(t, 2*atOnce, "the copier is refused l5-taken/l5-race", says(taken+"/l5-race is not a copy"))
	p.set(func() { p.slow = 0 })
	untouched("a race for the name", taken+"/l5-race")

	changeSecret(t, from, "l5-login", changed)
	within(t, atOnce, "a change reaches both copies", func() bool {
		return holds(to, "l5-login", changed) && holds(taken, "l5-declared", changed)
	})

	// Its own copy goes with its source.
	if err := direct.CoreV1().Secrets(from).Delete(context.Background(), "l5-stays", metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	within(t, atOnce, "the copy goes with its source", func() bool {
		_, err := direct.CoreV1().Secrets(to).Get(context.Background(), "l5-stays", metav1.GetOptions{})
		return apierrors.IsNotFound(err)
	})
	untouched("the end of a source", taken+"/l5-login", taken+"/l5-claimed", taken+"/l5-race")

	// The copier would delete a Secret of the source's name outside its list
	// that claims to be a copy.
	putSecret(t, shut, "l5-login", theirs, claim)
	changeSecret(t, from, "l5-login", value)
	time.Sleep(3 * time.Second)
	untouched("a claim outside the list", shut+"/l5-login")
	// The refusal ends its handling of Secrets, and every session meets it
	// again, until the claim is gone (README.md).
	t.Logf("with the refused deletion: copy changed %t", holds(to, "l5-login", value))
	if err := direct.CoreV1().Secrets(shut).Delete(context.Background(), "l5-login", metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	p.endSession(t)
	within(t, atOnce, "the next session carries on", func() bool { return holds(to, "l5-login", value) })

	// No value is in the log at its most talkative, in what the program answers
	// over HTTP, or in an event.
	said := out.tail(1 << 30)
	for _, path := range []string{"/health/live", "/health/ready", "/metrics"} {
		resp, err := http.Get(fmt.Sprintf("http://127.0.0.1:%d%s", out.port, path))
		if err != nil {
			t.Fatal(err)
		}
		body, err := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if err != nil {
			t.Fatal(err)
		}
		t.Logf("%s: %s, %d bytes", path, resp.Status, len(body))
		said += string(body)
	}
	events, err := direct.CoreV1().Events("").List(context.Background(), metav1.ListOptions{})
	if err != nil {
		t.Fatal(err)
	}
	said += fmt.Sprint(events.Items)
	t.Logf("%d bytes of log, answers and events read", len(said))
	for _, v := range []string{value, changed, theirs} {
		if strings.Contains(said, v) || strings.Contains(said, base64.StdEncoding.EncodeToString([]byte(v))) {
			t.Error("the value of a Secret is in what the copier says")
		}
	}
}
