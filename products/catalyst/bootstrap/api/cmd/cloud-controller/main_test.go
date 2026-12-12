package main

import (
	"reflect"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
)

func env(namespace string) func(string) string {
	return func(k string) string {
		if k == "POD_NAMESPACE" {
			return namespace
		}
		return ""
	}
}

var goodArgs = []string{
	"--provider=huawei",
	"--sovereign-fqdn=t1.example.test",
	"--cloud-region=region-b",
	"--member-selector=role=gateway",
	"--route-cronjob=kube-system/route-reconciler",
	"--cloud-api-insecure-tls=false",
	"--deployment-id=5b413990-1c2d",
	"--region-key=hw-me-east-215-b-rtz-prod",
	"--primary-region-key=hw-me-east-215-a-rtz-prod",
}

// doorArgs are the flags that name a region's doors.
var doorArgs = []string{"--deployment-id=d", "--region-key=hw-a-rtz-prod", "--primary-region-key=hw-a-rtz-prod"}

func TestParseSettings(t *testing.T) {
	s, err := parseSettings(goodArgs, env(" kube-system "))
	if err != nil {
		t.Fatal(err)
	}
	sel, err := labels.Parse("role=gateway")
	if err != nil {
		t.Fatal(err)
	}
	want := settings{
		provider:     "huawei",
		fqdn:         "t1.example.test",
		region:       "region-b",
		credsDir:     "/etc/catalyst/cloud-credentials",
		selector:     sel,
		routeCronJob: &types.NamespacedName{Namespace: "kube-system", Name: "route-reconciler"},
		insecureTLS:  "false",
		namespace:    "kube-system",
		deployment:   "5b413990-1c2d",
		regionKey:    "hw-me-east-215-b-rtz-prod",
		primaryKey:   "hw-me-east-215-a-rtz-prod",
	}
	if !reflect.DeepEqual(s, want) {
		t.Fatalf("settings\n got %+v\nwant %+v", s, want)
	}

	s, err = parseSettings(append([]string{"--provider=huawei", "--sovereign-fqdn=t1.example.test", "--cloud-api-insecure-tls=true", "--credentials-dir=/creds"}, doorArgs...), env("ns"))
	if err != nil {
		t.Fatal(err)
	}
	if s.routeCronJob != nil || s.credsDir != "/creds" || s.region != "" || !s.selector.Empty() {
		t.Fatalf("settings without the optional flags = %+v", s)
	}
	if s.sweepPeers {
		t.Fatal("without --sweep-peer-region-members the controller removes the other regions' members; want it to leave them")
	}

	s, err = parseSettings(append(append([]string{}, goodArgs...), "--sweep-peer-region-members=true"), env("ns"))
	if err != nil {
		t.Fatal(err)
	}
	if !s.sweepPeers {
		t.Fatal("--sweep-peer-region-members=true was not read")
	}
	if r := s.reconciler(nil, nil, nil); !r.SweepPeerRegionMembers {
		t.Fatal("--sweep-peer-region-members=true does not reach the reconciler")
	}
	s.sweepPeers = false
	if r := s.reconciler(nil, nil, nil); r.SweepPeerRegionMembers {
		t.Fatal("without --sweep-peer-region-members the reconciler removes the other regions' members")
	}
	if _, err := parseSettings(append(append([]string{}, goodArgs...), "--sweep-peer-region-members=maybe"), env("ns")); err == nil {
		t.Fatal("--sweep-peer-region-members=maybe was accepted")
	}
}

func TestParseSettingsRefuses(t *testing.T) {
	without := func(prefix string) []string {
		var out []string
		for _, a := range goodArgs {
			if !strings.HasPrefix(a, prefix) {
				out = append(out, a)
			}
		}
		return out
	}
	with := func(extra ...string) []string {
		return append(append([]string{}, goodArgs...), extra...)
	}
	cases := []struct {
		name      string
		args      []string
		namespace string
		want      string
	}{
		{"no provider", without("--provider="), "ns", "--provider is required"},
		{"blank provider", with("--provider= "), "ns", "--provider is required"},
		{"no domain", without("--sovereign-fqdn="), "ns", "--sovereign-fqdn is required"},
		{"no deployment id", without("--deployment-id="), "ns", "--deployment-id is required"},
		{"no region key", without("--region-key="), "ns", "--region-key is required"},
		{"blank region key", with("--region-key= "), "ns", "--region-key is required"},
		{"no primary region key", without("--primary-region-key="), "ns", "--primary-region-key is required"},
		{"empty credentials dir", with("--credentials-dir="), "ns", "--credentials-dir is required"},
		{"no TLS choice", without("--cloud-api-insecure-tls="), "ns", `--cloud-api-insecure-tls "" is not true or false`},
		{"bad TLS choice", with("--cloud-api-insecure-tls=yes"), "ns", `--cloud-api-insecure-tls "yes" is not true or false`},
		{"no namespace", goodArgs, " ", "the environment variable POD_NAMESPACE is required"},
		{"bad selector", with("--member-selector=role in (gateway"), "ns", `--member-selector "role in (gateway"`},
		{"route without namespace", with("--route-cronjob=route-reconciler"), "ns", "is not namespace/name"},
		{"route with an empty name", with("--route-cronjob=kube-system/"), "ns", "is not namespace/name"},
		{"route with an empty namespace", with("--route-cronjob=/route-reconciler"), "ns", "is not namespace/name"},
		{"route with three parts", with("--route-cronjob=a/b/c"), "ns", "is not namespace/name"},
		{"extra argument", with("now"), "ns", `unexpected arguments ["now"]`},
		{"unknown flag", with("--interval=30s"), "ns", "flag provided but not defined: -interval"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := parseSettings(tc.args, env(tc.namespace))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %v, want it to contain %q", err, tc.want)
			}
		})
	}
}

func TestFrontDoors(t *testing.T) {
	if d, err := frontDoors("huawei"); err != nil || d == nil {
		t.Fatalf("huawei: %v, %v", d, err)
	}
	if _, err := frontDoors("hetzner"); err == nil || err.Error() != `the adapter "hetzner" has no front-door reconciler` {
		t.Fatalf("hetzner: error = %v", err)
	}
	if _, err := frontDoors("no-such-cloud"); err == nil || !strings.Contains(err.Error(), "no-such-cloud") {
		t.Fatalf("unknown adapter: error = %v", err)
	}
}

func TestRunRefusesBeforeTheManagerStarts(t *testing.T) {
	t.Setenv("KUBECONFIG", "/dev/null")
	t.Setenv("POD_NAMESPACE", "kube-system")
	base := append([]string{"--sovereign-fqdn=t1.example.test", "--cloud-api-insecure-tls=false"}, doorArgs...)
	cases := []struct {
		name string
		args []string
		want string
	}{
		{"adapter without doors", append([]string{"--provider=hetzner"}, base...), "has no front-door reconciler"},
		{"no credential", append([]string{"--provider=huawei", "--credentials-dir=" + t.TempDir()}, base...), "holds no credential"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if err := run(tc.args); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("run error = %v, want it to contain %q", err, tc.want)
			}
		})
	}
}
