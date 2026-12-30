package bootstrapkit

import (
	"path/filepath"
	"regexp"
	"strconv"
	"testing"
	"time"
)

// envoyFirstBoot is the least time the Job must wait for the wildcard
// certificate. In one region that comes after about 50 minutes, more when an
// order is retried; in the second region of a pair it comes only after the
// regions are connected, and 6 hours were measured to be too short.
const envoyFirstBoot = 6 * 24 * time.Hour

// envoyDeadline is the least deadline of the Job.
const envoyDeadline = 7 * 24 * time.Hour

var (
	envoyPolls   = regexp.MustCompile(`for i in \$\(seq 1 (\d+)\); do`)
	envoyLast    = regexp.MustCompile(`if \[ "[^"]*" = "(\d+)" \]`)
	envoySleep   = regexp.MustCompile(`(?m)^\s*sleep (\d+)$`)
	envoyRollout = regexp.MustCompile(`rollout status .*--timeout=(\d+m)`)
)

// TestEnvoyTLSRestartJobOutlastsAFirstBoot holds the bounds of the Job that
// restarts cilium-envoy once the wildcard certificate exists. The Job can start
// before the parts of the kit that issue the certificate; a Failed Job of a
// fixed name is never run again, so it may not give up before the certificate
// can be there, and its deadline may not cut its own waits short. The tree
// sovereign-tls has no region value; a Sovereign of one region and a region of
// a pair apply this same Job, and the test renders both to prove it.
func TestEnvoyTLSRestartJobOutlastsAFirstBoot(t *testing.T) {
	dir := filepath.Join(repoRoot(t), "clusters", "_template", "sovereign-tls")
	for _, tc := range []struct{ name, self, writer, follower string }{
		{"single region", "", "", ""},
		{"writer of a pair", "region-a", "region-a", "region-b"},
		{"follower of a pair", "region-b", "region-a", "region-b"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			job := cbFind(n331Tree(t, repoRoot(t), map[string]string{
				"SOVEREIGN_FQDN":                n331FQDN,
				"SOVEREIGN_FQDN_DASHED":         "render-test",
				"PARENT_DOMAINS_LISTENERS_YAML": "[]",
				"CONSOLE_LISTENERS_YAML":        "[]",
				"SOVEREIGN_REGION_KEY":          tc.self,
				"SOVEREIGN_PRIMARY_REGION":      tc.writer,
				"SOVEREIGN_REPLICA_REGION":      tc.follower,
			}), "Job", "kube-system", "cilium-envoy-tls-restart")
			if job == nil {
				t.Fatalf("no Job kube-system/cilium-envoy-tls-restart in %s", dir)
			}
			seconds, ok := dig(job, "spec", "activeDeadlineSeconds").(int)
			if !ok {
				t.Fatal("the Job has no activeDeadlineSeconds")
			}
			deadline := time.Duration(seconds) * time.Second

			containers := list(dig(job, "spec", "template", "spec", "containers"))
			if len(containers) != 1 {
				t.Fatalf("the Job has %d containers, want 1", len(containers))
			}
			container, _ := containers[0].(map[string]any)
			command := list(container["command"])
			if len(command) == 0 {
				t.Fatal("the container has no command")
			}
			script, _ := command[len(command)-1].(string)

			polls := envoyNumber(t, script, envoyPolls)
			if last := envoyNumber(t, script, envoyLast); last != polls {
				t.Errorf("the loop runs %d times but gives up at %d", polls, last)
			}
			wait := time.Duration(polls*envoyNumber(t, script, envoySleep)) * time.Second
			m := envoyRollout.FindStringSubmatch(script)
			if m == nil {
				t.Fatal("the script has no bounded rollout wait")
			}
			rollout, err := time.ParseDuration(m[1])
			if err != nil {
				t.Fatal(err)
			}

			if wait < envoyFirstBoot {
				t.Errorf("the Job waits %s for the certificate, want at least %s", wait, envoyFirstBoot)
			}
			if deadline < envoyDeadline {
				t.Errorf("activeDeadlineSeconds is %s, want at least %s", deadline, envoyDeadline)
			}
			if wait+rollout >= deadline {
				t.Errorf("activeDeadlineSeconds (%s) ends the Job inside its own waits (%s + %s)", deadline, wait, rollout)
			}
			if got := dig(job, "metadata", "annotations", "kustomize.toolkit.fluxcd.io/force"); got != "enabled" {
				t.Errorf("annotation kustomize.toolkit.fluxcd.io/force is %v, want enabled: a changed Job cannot be applied in place", got)
			}
			if ttl := dig(job, "spec", "ttlSecondsAfterFinished"); ttl != nil {
				t.Errorf("ttlSecondsAfterFinished is %v: Flux would re-create the Job and restart envoy again and again", ttl)
			}
		})
	}
}

func envoyNumber(t *testing.T, script string, re *regexp.Regexp) int {
	t.Helper()
	m := re.FindStringSubmatch(script)
	if m == nil {
		t.Fatalf("the script has no text that matches %s", re)
	}
	n, err := strconv.Atoi(m[1])
	if err != nil {
		t.Fatal(err)
	}
	return n
}
