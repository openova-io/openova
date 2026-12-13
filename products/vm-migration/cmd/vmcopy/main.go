// Command vmcopy copies the disks of a virtual machine to block devices. It is
// the container of the copy Jobs of the vm-migration controller: each Job runs
// one command and the command reports its outcome as one JSON document in the
// termination log of the container, where the controller reads it.
package main

import (
	"context"
	"os"
	"os/signal"
	"syscall"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	code := newApp().run(ctx, os.Args[1:], os.Stdout, os.Stderr)
	stop()
	os.Exit(code)
}
