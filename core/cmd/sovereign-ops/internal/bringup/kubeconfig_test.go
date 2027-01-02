package bringup

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The Secret of the peer regions' kubeconfigs names a region by its region key,
// <cloud region>-<number>; the caller asks by the canonical id.
func TestPeersFindsTheKubeconfigByTheRegionKey(t *testing.T) {
	const peer = "aws-eu-central-1-rtz-prod"
	kc := "contexts: [{name: c, context: {cluster: k, user: u}}]\ncurrent-context: c\nclusters: [{name: k, cluster: {server: 'https://peer.example.test:6443'}}]\nusers: [{name: u, user: {token: t1}}]\n"
	for name, tc := range map[string]struct {
		files []string
		want  string
	}{
		"the region key":     {files: []string{"eu-central-1-1.yaml"}},
		"the canonical id":   {files: []string{peer + ".yaml"}},
		"no file":            {want: "the kubeconfig of region " + peer},
		"another region":     {files: []string{"eu-west-1-1.yaml"}, want: "the kubeconfig of region " + peer},
		"two for one region": {files: []string{"eu-central-1-1.yaml", peer + ".yaml"}, want: "two kubeconfigs"},
	} {
		dir := t.TempDir()
		for _, f := range tc.files {
			if err := os.WriteFile(filepath.Join(dir, f), []byte(kc), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		got, err := Peers(dir, []string{peer})
		if tc.want == "" && (err != nil || got[peer] == nil) {
			t.Errorf("%s: %v, %v", name, got, err)
		}
		if tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)) {
			t.Errorf("%s: %v, want %q", name, err, tc.want)
		}
	}
}

// A peer without a kubeconfig, or with one that is no kubeconfig, is named in
// the error, and the other peers are reached.
func TestPeersReachesTheOthers(t *testing.T) {
	dir := t.TempDir()
	kc := "contexts: [{name: c, context: {cluster: k, user: u}}]\ncurrent-context: c\nclusters: [{name: k, cluster: {server: 'https://peer.example.test:6443'}}]\nusers: [{name: u, user: {token: t1}}]\n"
	for f, s := range map[string]string{"aws-a-rtz-prod.yaml": kc, "aws-b-rtz-prod.yaml": "no kubeconfig"} {
		if err := os.WriteFile(filepath.Join(dir, f), []byte(s), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	got, err := Peers(dir, []string{"aws-a-rtz-prod", "aws-b-rtz-prod", "aws-c-rtz-prod"})
	var missed Unreached
	if !errors.As(err, &missed) || len(got) != 1 || got["aws-a-rtz-prod"] == nil || len(missed) != 2 ||
		errors.Is(missed["aws-b-rtz-prod"], ErrNoKubeconfig) || !errors.Is(missed["aws-c-rtz-prod"], ErrNoKubeconfig) {
		t.Errorf("%v, %v", got, err)
	}
}
