package bootstrapkit

// No node changes its own packages (ADR-0046).
//
// The package timer of a node's operating system started an upgrade on a live
// cluster; the upgrade restarted the network service, and the tunnel between two
// regions was down. Two things hold the rule: every document a node boots with
// masks the timers in bootcmd, and the one owner of the periodic settings, the
// DaemonSet of bp-kured, writes 0 for each. A stock image may have started the
// timers before cloud-init reaches bootcmd, so the line there stops them too; a
// node of AWS boots from the platform's own image, which carries the masks. This
// test reads the sources, so a new cloud or a new node role without the line
// fails here; the module tests read the rendered document.

import (
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

const (
	maskAndStopPackageTimers = "bootcmd:\n- systemctl mask --now apt-daily.timer apt-daily-upgrade.timer unattended-upgrades\n"
	maskPackageTimers        = "bootcmd:\n- systemctl mask apt-daily.timer apt-daily-upgrade.timer unattended-upgrades\n"
)

// The documents of nodes that boot from the platform's own image.
var bootsFromNodeImage = []string{
	"infra/providers/aws/cloudinit-worker.tftpl",
	"infra/providers/aws/day2/nodepool/cloudinit-worker.tftpl",
}

var cloudConfigHeader = regexp.MustCompile(`(?m)^#cloud-config\s*$`)

// A command that takes a mask away or starts one of the units again.
var packageTimerBackOn = regexp.MustCompile(`(unmask|enable|start|restart)\b[^\n]*(apt-daily|unattended-upgrades?(\.service)?\b)`)

func TestEveryNodeMasksItsPackageTimers(t *testing.T) {
	root := repoRoot(t)
	docs := nodeDocuments(t, root)
	for _, want := range []string{
		"infra/providers/_shared/cloudinit-control-plane.tftpl",
		"infra/providers/aws/cloudinit-worker.tftpl",
		"infra/providers/aws/day2/nodepool/cloudinit-worker.tftpl",
		"infra/providers/aws/node-image/build-user-data.tftpl",
		"infra/providers/hetzner/cloudinit-worker.tftpl",
		"infra/providers/huawei/cloudinit-worker.tftpl",
		"infra/providers/huawei/day2/nodepool/cloudinit-worker.tftpl",
		"platform/cluster-autoscaler-hcloud/chart/templates/_worker-cloudinit.tpl",
	} {
		if !slices.Contains(docs, want) {
			t.Errorf("%s is not among the documents this test found: %v", want, docs)
		}
	}
	for _, rel := range docs {
		body := readTimerSource(t, root, rel)
		line := maskAndStopPackageTimers
		if slices.Contains(bootsFromNodeImage, rel) {
			line = maskPackageTimers
		}
		if n := strings.Count(body, line); n != 1 {
			t.Errorf("%s: %q occurs %d times, want once", rel, line, n)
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

// nodeDocuments returns every cloud-init document of a node below infra and
// platform, found by its name or by its first line.
func nodeDocuments(t *testing.T, root string) []string {
	t.Helper()
	var docs []string
	for _, top := range []string{"infra", "platform"} {
		err := filepath.WalkDir(filepath.Join(root, top), func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			rel, err := filepath.Rel(root, path)
			if err != nil {
				return err
			}
			if d.IsDir() {
				// The nodes of the local provider are containers without package timers.
				if rel == "infra/providers/local" || slices.Contains([]string{"tests", "testdata", ".terraform", "node_modules"}, d.Name()) {
					return filepath.SkipDir
				}
				return nil
			}
			ext := filepath.Ext(path)
			if !slices.Contains([]string{".tftpl", ".tpl", ".yaml", ".yml"}, ext) {
				return nil
			}
			if strings.HasPrefix(d.Name(), "cloudinit-") && ext == ".tftpl" || cloudConfigHeader.MatchString(readTimerSource(t, root, rel)) {
				docs = append(docs, rel)
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	return docs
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
