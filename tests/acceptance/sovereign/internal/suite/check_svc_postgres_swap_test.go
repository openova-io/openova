package suite

import (
	"context"
	"errors"
	"io"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

const (
	swapPGE1 = "mounted/data/gate-svc-g05/shared/binding-database/e1"
	swapPGE2 = "mounted/data/gate-svc-g05/shared/binding-database/e2"
)

// TestSvcSwapPGScripts: the registered SVC-G05 reads OpenBao with a token of
// gate-svc-g05 and the workload role, and writes as the producer at version 0
// under the id of SVC-G05; the intent repository is the one of gate-svc-g05.
func TestSvcSwapPGScripts(t *testing.T) {
	var read, write string
	kubectl := func(_ kube.Region, _ context.Context, stdin io.Reader, args ...string) ([]byte, error) {
		in := ""
		if stdin != nil {
			b, _ := io.ReadAll(stdin)
			in = string(b)
		}
		switch line := strings.Join(args, " "); {
		case line == "-n openbao get pods -l "+secScopeBaoPods+" --field-selector=status.phase=Running -o jsonpath={.items[*].metadata.name}":
			return []byte("openbao-0"), nil
		case line == "-n gate-svc-g05 create token default --duration=10m --audience=openbao":
			return []byte("a.b.c\n"), nil
		case line == "-n seaweedfs create token object-bucket --duration=10m --audience=openbao":
			return []byte("d.e.f\n"), nil
		case line == "-n openbao exec -i openbao-0 -c openbao -- sh -s" && strings.Contains(in, "role='producer-binding'"):
			write = in
			return []byte("refused\n"), nil
		case line == "-n openbao exec -i openbao-0 -c openbao -- sh -s":
			read = in
			return []byte("ok bp-postgres-managed\n"), nil
		default:
			return nil, errors.New("unexpected kubectl " + line)
		}
	}
	// The registered check's own OpenBao client, with only its kubectl replaced.
	registered, _ := registry["SVC-G05"].(svcSwapCheck)
	bao, ok := registered.bao.(svcSwapBao)
	if !ok || bao.kubectl == nil {
		t.Fatalf("the registered SVC-G05 has no OpenBao client: %#v", registered.bao)
	}
	bao.kubectl = kubectl
	providers, err := bao.providers(context.Background(), kube.Region{}, swapPGE2)
	if want := map[string]string{swapPGE2: "bp-postgres-managed"}; err != nil || !reflect.DeepEqual(providers, want) {
		t.Errorf("providers %v %v, want %v", providers, err, want)
	}
	for _, want := range []string{"jwt='a.b.c'", "role='workload'", "-field=provider", "'gate-svc-g05/shared/binding-database/e2'"} {
		if !strings.Contains(read, want) {
			t.Errorf("the read script has no %q: %q", want, read)
		}
	}
	if answer, err := bao.overwrite(context.Background(), kube.Region{}, swapPGE1); answer != "refused" || err != nil {
		t.Errorf("the second write: %q %v", answer, err)
	}
	for _, want := range []string{"jwt='d.e.f'", "role='producer-binding'", "-cas=0", "provider=SVC-G05", "'gate-svc-g05/shared/binding-database/e1'"} {
		if !strings.Contains(write, want) {
			t.Errorf("the write script has no %q: %q", want, write)
		}
	}
	if strings.Contains(write, "gate-svc-g02") || strings.Contains(read, "gate-svc-g02") {
		t.Errorf("a script names the Organization of SVC-G02: %q %q", read, write)
	}
	if in := svcSwapReadIn("gate-svc-g05"); !strings.Contains(in, "/api/v1/repos/gate-svc-g05/catalyst-tenant/contents/$1?ref=main") {
		t.Errorf("the read of the intent repository is %q", in)
	}
}

// TestSvcSwapPGRegistered: the registry holds SVC-G05 as the shared-mode
// journey on postgres v1 with waits of 40 minutes, and SVC-G02 on the object
// bucket with waits of 15 minutes.
func TestSvcSwapPGRegistered(t *testing.T) {
	c, ok := registry["SVC-G05"].(svcSwapCheck)
	if !ok {
		t.Fatalf("the registry must hold the shared-mode check SVC-G05, holds %T", registry["SVC-G05"])
	}
	cs := c.cs
	if got, want := []string{cs.id, cs.org, cs.app, cs.consumer, cs.alias, cs.capability, cs.shared, cs.instance},
		[]string{"SVC-G05", "gate-svc-g05", "svc-g05", "bp-capability-probe", "database", "postgres", "bp-postgres-managed", "bp-postgres-managed"}; !reflect.DeepEqual(got, want) {
		t.Errorf("the case is %q; want %q", got, want)
	}
	if want := (svcSwapWaits{served: 40 * time.Minute, proof: 40 * time.Minute, every: 10 * time.Second}); c.waits != want {
		t.Errorf("the waits are %+v; want %+v", c.waits, want)
	}
	if c.kubectl == nil || c.ensure == nil || c.install == nil || c.remove == nil || c.bao == nil || c.git == nil || c.catalogue == nil {
		t.Errorf("the registered check lacks a reader or a writer")
	}
	if g, ok := c.git.(svcSwapGitHost); !ok || g.cs.id != "SVC-G05" || g.cs.org != "gate-svc-g05" {
		t.Errorf("the Git host of SVC-G05 is %T for %q", c.git, g.cs.org)
	}
	if b, ok := c.bao.(svcSwapBao); !ok || b.cs.id != "SVC-G05" || b.cs.org != "gate-svc-g05" {
		t.Errorf("the OpenBao client of SVC-G05 is %T for %q", c.bao, b.cs.org)
	}
	g02, ok := registry["SVC-G02"].(svcSwapCheck)
	if !ok || g02.cs.org != "gate-svc-g02" || g02.cs.shared != "bp-object-bucket" || g02.cs.capability != "object-storage" ||
		g02.waits != (svcSwapWaits{served: 15 * time.Minute, proof: 15 * time.Minute, every: 10 * time.Second}) {
		t.Errorf("the registered SVC-G02 is %+v with waits %+v", g02.cs, g02.waits)
	}
}
