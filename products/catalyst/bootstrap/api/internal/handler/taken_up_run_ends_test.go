package handler

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// An installation that goes on by itself after a restart is a run of its
// deployment as the first one was: a wipe or a removal ends it, and it builds
// nothing after that (CLD-605, SEC-654).
func TestInstallation_TakenUpAfterARestartIsARunThatARemovalEnds(t *testing.T) {
	in := newTwoCloudInstall(t)
	id := in.killedInTheMiddle(t, s5A)
	for _, name := range []string{"cut", "reached"} {
		if err := os.Remove(filepath.Join(in.dir, name)); err != nil && !errors.Is(err, fs.ErrNotExist) {
			t.Fatal(err)
		}
	}
	in.flag(t, "hold", id) // the second run stands in the apply of the first cloud, too
	t.Cleanup(func() { in.flag(t, "cut", "") })
	before := len(in.applied(t))

	second := in.program(t, silentLogger())
	dep := loaded(t, second, id)
	inAMinute(t, "the installation goes on after the restart", func() bool {
		_, err := os.Stat(filepath.Join(in.dir, "reached"))
		return err == nil
	})
	if !second.Provisioning.End(id) {
		t.Fatal("the group knows no run of the installation, so a wipe would work beside it")
	}
	waitForGoroutine(t, second, id)
	if status, text := stateOf(dep); status != "failed" {
		t.Errorf("after its end the installation is %q (%s), want failed", status, text)
	}
	if applied := in.applied(t)[before:]; len(applied) != 1 || strings.HasSuffix(applied[0], "~r1") {
		t.Errorf("the run that was ended applied %q, want the first cloud alone", applied)
	}
}
