package firstboot

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// What a repeated preparation may write on a disk that its owner used again.

const sysDiskA = "/sys/class/block/nvme0n1"

// halfPrepared is a machine whose preparation broke off at the first format.
func halfPrepared(t *testing.T) *standIn {
	t.Helper()
	s := newStandIn(t)
	s.failing = "mkfs.ext4"
	if _, err := s.m.prepare(context.Background(), testPlan(diskA)); err == nil {
		t.Fatal("no error")
	}
	s.failing = ""
	return s
}

func TestAFileSystemOfTheOwnerIsNotFormatted(t *testing.T) {
	s := halfPrepared(t)
	s.put(sysDiskA+"p3/fsuuid", "of-the-owner")
	if _, err := s.m.prepare(context.Background(), testPlan(diskA)); err == nil || !strings.Contains(err.Error(), "of-the-owner") {
		t.Errorf("the refusal does not say why: %v", err)
	}
	if s.formats != nil {
		t.Errorf("formatted: %v", s.formats)
	}
}

func TestTheEndOfTheTerminalEndsTheRun(t *testing.T) {
	ctx, stop := hangUp(context.Background())
	defer stop()
	if err := unix.Kill(os.Getpid(), unix.SIGHUP); err != nil {
		t.Fatal(err)
	}
	select {
	case <-ctx.Done():
	case <-time.After(10 * time.Second):
		t.Error("the run goes on")
	}
}
