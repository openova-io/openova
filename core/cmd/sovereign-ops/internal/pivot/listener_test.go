package pivot

import (
	"context"
	"strings"
	"testing"
)

// TestPeerAddr: the peer's OpenBao is dialled with the scheme and the port of
// the own region's address, so both regions are dialled at the same stage.
func TestPeerAddr(t *testing.T) {
	for own, want := range map[string]string{
		"https://openbao.openbao.svc.cluster.local:8202": "https://openbao-region-b.openbao.svc.cluster.local:8202",
		"http://openbao.openbao.svc.cluster.local:8200":  "http://openbao-region-b.openbao.svc.cluster.local:8200",
		"http://openbao.openbao.svc.cluster.local":       "http://openbao-region-b.openbao.svc.cluster.local:8200",
		"https://openbao.openbao.svc.cluster.local":      "https://openbao-region-b.openbao.svc.cluster.local:8202",
		"https://openbao.openbao.svc.cluster.local:9443": "https://openbao-region-b.openbao.svc.cluster.local:9443",
		"://not a url": "https://openbao-region-b.openbao.svc.cluster.local:8202",
	} {
		if got := peerAddr(own, "region-b"); got != want {
			t.Errorf("peerAddr(%q) = %q, want %q", own, got, want)
		}
	}
}

// TestTofuCA: OpenTofu's key provider gets the listener CA only when the
// store is dialled over https.
func TestTofuCA(t *testing.T) {
	cfg := config{baoAddr: "https://openbao.openbao.svc.cluster.local:8202", caFile: "/etc/openbao-listener-ca/ca.crt"}
	if got := tofuCA(cfg); got != cfg.caFile {
		t.Errorf("over https: %q", got)
	}
	cfg.baoAddr = "http://openbao.openbao.svc.cluster.local:8200"
	if got := tofuCA(cfg); got != "" {
		t.Errorf("over http: %q", got)
	}
}

// TestExecRunnerPassesTheListenerCA: BAO_CACERT reaches the program when set,
// and no other variable of the Pod does.
func TestExecRunnerPassesTheListenerCA(t *testing.T) {
	t.Setenv("BAO_CACERT", "/from/the/pod")
	out, _, code, err := execRunner{bin: "env", baoCA: "/etc/openbao-listener-ca/ca.crt"}.run(context.Background(), t.TempDir(), nil, nil)
	if err != nil || code != 0 || !strings.Contains(string(out), "BAO_CACERT=/etc/openbao-listener-ca/ca.crt\n") || strings.Contains(string(out), "/from/the/pod") {
		t.Errorf("with the CA: %q %d %v", out, code, err)
	}
	out, _, code, err = execRunner{bin: "env"}.run(context.Background(), t.TempDir(), nil, nil)
	if err != nil || code != 0 || strings.Contains(string(out), "BAO_CACERT") {
		t.Errorf("without the CA: %q %d %v", out, code, err)
	}
}
