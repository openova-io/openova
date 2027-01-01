// machine-start is the one program of our own in a machine image. It runs before the network
// starts and turns the cloud's description of the network into NetworkManager's files, and it
// runs in the start-up image when no root disk is found and says so on every console.
package main

import (
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

const usage = `usage: machine-start network
       machine-start report [-again 5m]`

func main() {
	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, usage)
		os.Exit(2)
	}
	var err error
	switch os.Args[1] {
	case "network":
		err = network(os.Getenv("STATE_DIRECTORY"))
	case "report":
		err = report(os.Args[2:])
	default:
		fmt.Fprintln(os.Stderr, usage)
		os.Exit(2)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "machine-start:", err)
		os.Exit(1)
	}
}

// network writes the files under /run, so a description that is gone leaves nothing behind.
// Without a usable description it writes nothing: NetworkManager then asks for an address by
// DHCP on every card, which is its own default.
func network(state string) error {
	raw, from, err := describe(state)
	if err != nil {
		return err
	}
	if raw == nil {
		fmt.Println("the cloud gave no description of the network: every card asks for an address by DHCP")
		return nil
	}
	plan, err := planNetwork(raw)
	if err != nil {
		return fmt.Errorf("%s: %w", from, err)
	}
	for _, note := range plan.Notes {
		fmt.Println(note)
	}
	if len(plan.Files) == 0 {
		fmt.Printf("%s names no card for the network: every card asks for an address by DHCP\n", from)
		return nil
	}
	if err := plan.write("/run/NetworkManager"); err != nil {
		return err
	}
	fmt.Printf("%d connections written from %s\n", len(plan.Files), from)
	return nil
}

// report writes the report once. With -again it stays that long, for a person who opens the
// console late, reads the machine a second time (a disk that came late shows then) and writes
// the report again. The caller starts the machine again afterwards.
func report(args []string) error {
	flags := flag.NewFlagSet("report", flag.ContinueOnError)
	again := flags.Duration("again", 0, "write the report a second time after this long")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if err := toConsoles(look("/").text(*again)); err != nil || *again == 0 {
		return err
	}
	<-time.After(*again)
	return toConsoles(look("/").text(0))
}

// toConsoles writes to every console the kernel uses, a screen and a serial line alike.
func toConsoles(text string) error {
	raw, err := os.ReadFile("/proc/consoles")
	if err != nil {
		return err
	}
	names := consoles(string(raw))
	if len(names) == 0 {
		return errors.New("the kernel names no console")
	}
	var failed []error
	for _, name := range names {
		if err := writeConsole(filepath.Join("/dev", name), text); err != nil {
			failed = append(failed, err)
		}
	}
	return errors.Join(failed...)
}

func writeConsole(path, text string) error {
	f, err := os.OpenFile(path, os.O_WRONLY, 0) //nolint:gosec // G304: a console that the kernel names
	if err != nil {
		return err
	}
	_, err = f.WriteString(text)
	return errors.Join(err, f.Close())
}
