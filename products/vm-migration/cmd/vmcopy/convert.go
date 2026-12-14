package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"strings"

	"github.com/openova-io/openova/products/vm-migration/internal/convert"
	"github.com/openova-io/openova/products/vm-migration/internal/result"
)

// listFlag is a flag that may be given more than once. Its values are read by
// the command's check, so the flag package never prints one.
type listFlag []string

func (f *listFlag) String() string { return strings.Join(*f, " ") }

func (f *listFlag) Set(s string) error {
	*f = append(*f, s)
	return nil
}

type convertFlags struct {
	disks, nics, oldIfNames listFlag
	family, firmware        string
}

func (a *app) convertFlags(fs *flag.FlagSet) func() (command, error) {
	var f convertFlags
	fs.Var(&f.disks, "disk", "the device path of a copied disk; repeat it for every disk, the system disk first")
	fs.StringVar(&f.family, "guest-family", "", "the operating system family of the guest: linux or windows")
	fs.StringVar(&f.firmware, "firmware", "", "how the guest boots: bios or efi")
	fs.Var(&f.nics, "nic", "the network interface, given once: <old mac>=<new mac>,ip=<a.b.c.d>,prefix=<n>,gw=<a.b.c.d>[,dns=<a.b.c.d>[;<a.b.c.d>]]")
	fs.Var(&f.oldIfNames, "old-ifname", "<old mac>=<name>: the name a linux guest gave the interface, kept under the new address")
	return func() (command, error) {
		o := convert.Options{Disks: f.disks, Family: convert.Family(f.family), Firmware: convert.Firmware(f.firmware), WorkDir: a.workDir, Run: a.runner}
		switch {
		case len(f.disks) == 0:
			return nil, errors.New("--disk is required")
		case o.Family != convert.Linux && o.Family != convert.Windows:
			return nil, fmt.Errorf("--guest-family is %q, want linux or windows", f.family)
		case o.Firmware != convert.BIOS && o.Firmware != convert.EFI:
			return nil, fmt.Errorf("--firmware is %q, want bios or efi", f.firmware)
		case len(f.nics) != 1:
			return nil, fmt.Errorf("--nic is given %d times, want once", len(f.nics))
		case len(f.oldIfNames) > 1:
			return nil, errors.New("--old-ifname is given twice")
		case len(f.oldIfNames) == 1 && o.Family != convert.Linux:
			return nil, errors.New("--old-ifname is for a linux guest only")
		}
		var err error
		if o.NIC, err = convert.ParseNIC(f.nics[0]); err != nil {
			return nil, fmt.Errorf("--nic: %w", err)
		}
		if len(f.oldIfNames) == 1 {
			mac, name, err := convert.ParseOldIfName(f.oldIfNames[0])
			switch {
			case err != nil:
				return nil, fmt.Errorf("--old-ifname: %w", err)
			case mac != o.NIC.OldMAC:
				return nil, fmt.Errorf("--old-ifname: %s is not the old hardware address of --nic", mac)
			}
			o.OldIfName = name
		}
		if err := o.Check(); err != nil {
			return nil, err
		}
		return func(ctx context.Context, log io.Writer) result.Result {
			return a.convert(ctx, log, o)
		}, nil
	}
}

func (a *app) convert(ctx context.Context, log io.Writer, o convert.Options) result.Result {
	o.Log = log
	res := result.Result{Disks: []result.Disk{}}
	say(log, "converting the %s guest on %d disks in place\n", o.Family, len(o.Disks))
	if err := convert.Run(ctx, o); err != nil {
		reason := result.ConversionFailed
		var e *convert.Error
		if errors.As(err, &e) {
			reason = e.Reason
		}
		res.Error = failure(ctx, reason, err)
		return res
	}
	res.OK = true
	return res
}
