package bootstrapkit

// No node changes its own packages (ADR-0046).
//
// The package timer of a node's operating system started an upgrade on a live
// cluster; the upgrade restarted the network service, and the tunnel between two
// regions was down. Two things hold the rule: every document a node boots with
// masks the timers in bootcmd, which cloud-init runs before the system starts
// them, and the one owner of the periodic settings, the DaemonSet of bp-kured,
// writes 0 for each. This test reads the sources, so a new cloud or a new node
// role without the line fails here; the module tests read the rendered document.

import (
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

const maskPackageTimers = "bootcmd:\n- systemctl mask apt-daily.timer apt-daily-upgrade.timer unattended-upgrades\n"

// A command that takes a mask away or starts one of the units again.
var packageTimerBackOn = regexp.MustCompile(`(unmask|enable|start|restart)\b[^\n]*(apt-daily|unattended-upgrades?(\.service)?\b)`)

func TestEveryNodeMasksItsPackageTimers(t *testing.T) {
	root := repoRoot(t)
	docs := []string{
		"infra/providers/aws/node-image/build-user-data.tftpl",
		"platform/cluster-autoscaler-hcloud/chart/templates/_worker-cloudinit.tpl",
	}
	err := filepath.WalkDir(filepath.Join(root, "infra/providers"), func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		// The nodes of the local provider are containers without package timers.
		if d.IsDir() && rel == "infra/providers/local" {
			return filepath.SkipDir
		}
		if !d.IsDir() && strings.HasPrefix(d.Name(), "cloudinit-") && strings.HasSuffix(d.Name(), ".tftpl") {
			docs = append(docs, rel)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"infra/providers/_shared/cloudinit-control-plane.tftpl",
		"infra/providers/aws/cloudinit-worker.tftpl",
		"infra/providers/hetzner/cloudinit-worker.tftpl",
		"infra/providers/huawei/cloudinit-worker.tftpl",
	} {
		if !slices.Contains(docs, want) {
			t.Errorf("%s is not among the documents this test found: %v", want, docs)
		}
	}
	for _, rel := range docs {
		body := readTimerSource(t, root, rel)
		if n := strings.Count(body, maskPackageTimers); n != 1 {
			t.Errorf("%s: the bootcmd that masks the package timers occurs %d times, want once", rel, n)
		}
		if n := strings.Count(body, "\nbootcmd:"); n != 1 {
			t.Errorf("%s: %d bootcmd keys, want one; the later key replaces the earlier", rel, n)
		}
		if hit := packageTimerBackOn.FindString(body); hit != "" {
			t.Errorf("%s turns the package timers on again: %s", rel, hit)
		}
	}

	// The control plane of AWS boots from a document that main.tf writes itself.
	line := strings.ReplaceAll(maskPackageTimers, "\n", `\n`)
	if n := strings.Count(readTimerSource(t, root, "infra/providers/aws/main.tf"), `"#cloud-config\n`+line+`runcmd:`); n != 1 {
		t.Errorf("infra/providers/aws/main.tf: control_plane_user_data masks the package timers %d times, want once", n)
	}
}

func TestPeriodicPackageSettingsAreOff(t *testing.T) {
	body := readTimerSource(t, repoRoot(t), "platform/kured/chart/templates/node-patch-config.yaml")
	settings := regexp.MustCompile(`(?m)^\s*APT::Periodic::([A-Za-z-]+) "([^"]*)";$`).FindAllStringSubmatch(body, -1)
	got := map[string]string{}
	for _, s := range settings {
		got[s[1]] = s[2]
		if s[2] != "0" {
			t.Errorf("APT::Periodic::%s is %q, want 0", s[1], s[2])
		}
	}
	for _, key := range []string{"Update-Package-Lists", "Unattended-Upgrade"} {
		if _, ok := got[key]; !ok {
			t.Errorf("node-patch-config does not set APT::Periodic::%s; the image's own value would stay", key)
		}
	}
}

func readTimerSource(t *testing.T, root, rel string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(root, rel)) //nolint:gosec // a file of this repository
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}
