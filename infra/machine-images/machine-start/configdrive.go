package main

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

const (
	networkFile = "openstack/latest/network_data.json"
	savedName   = "network_data.json"
)

// describe returns the cloud's description of the network and where it came from. The drive the
// cloud hands over wins. A cloud may take it away after the first start, so the last description
// is kept in the state directory, and it counts only while one of its cards is in this machine:
// a disk that was copied to another machine does not carry the first machine's addresses along.
func describe(state string) (raw []byte, from string, err error) {
	for _, label := range []string{"config-2", "CONFIG-2"} {
		device := filepath.Join("/dev/disk/by-label", label)
		if _, err := os.Stat(device); err != nil {
			continue
		}
		raw, err := readDrive(device)
		if errors.Is(err, fs.ErrNotExist) {
			break
		}
		if err != nil {
			return nil, "", fmt.Errorf("the config drive %s: %w", device, err)
		}
		if state != "" {
			if err := os.WriteFile(filepath.Join(state, savedName), raw, 0o600); err != nil {
				return nil, "", err
			}
		}
		return raw, "the config drive", nil
	}
	if state == "" {
		return nil, "", nil
	}
	raw, err = os.ReadFile(filepath.Join(state, savedName)) //nolint:gosec // G304: the folder systemd gives this service
	if errors.Is(err, fs.ErrNotExist) {
		return nil, "", nil
	}
	if err != nil {
		return nil, "", err
	}
	if !forThisMachine(raw, cardAddresses("/")) {
		fmt.Println("the description kept from an earlier start names no card of this machine: not used")
		return nil, "", nil
	}
	return raw, "the description kept from an earlier start", nil
}

func readDrive(device string) (raw []byte, err error) {
	dir, err := os.MkdirTemp("/run", "config-drive-")
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, os.Remove(dir)) }()
	const flags = syscall.MS_RDONLY | syscall.MS_NOSUID | syscall.MS_NODEV | syscall.MS_NOEXEC
	if syscall.Mount(device, dir, "iso9660", flags, "") != nil {
		if err := syscall.Mount(device, dir, "vfat", flags, ""); err != nil {
			return nil, fmt.Errorf("neither iso9660 nor vfat: %w", err)
		}
	}
	defer func() { err = errors.Join(err, syscall.Unmount(dir, 0)) }()
	return os.ReadFile(filepath.Join(dir, networkFile)) //nolint:gosec // G304: a fixed name on the drive mounted above
}

// cardAddresses returns the hardware address of every network card, in small letters.
func cardAddresses(root string) map[string]bool {
	out := map[string]bool{}
	files, _ := filepath.Glob(filepath.Join(root, "sys/class/net/*/address"))
	for _, f := range files {
		raw, _ := os.ReadFile(f)                                           //nolint:gosec // G304: an attribute of a network card in /sys
		if a := strings.ToLower(strings.TrimSpace(string(raw))); a != "" { // some links have none
			out[a] = true
		}
	}
	return out
}
