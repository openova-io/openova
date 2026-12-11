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
}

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
	}
	if !reflect.DeepEqual(s, want) {
		t.Fatalf("settings\n got %+v\nwant %+v", s, want)
	}

	s, err = parseSettings([]string{"--provider=huawei", "--sovereign-fqdn=t1.example.test", "--cloud-api-insecure-tls=true", "--credentials-dir=/creds"}, env("ns"))
	if err != nil {
		t.Fatal(err)
	}
	if s.routeCronJob != nil || s.credsDir != "/creds" || s.region != "" || !s.selector.Empty() {
		t.Fatalf("settings without the optional flags = %+v", s)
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
	base := []string{"--sovereign-fqdn=t1.example.test", "--cloud-api-insecure-tls=false"}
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
