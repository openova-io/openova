package main

// The port of act's artifact server.
//
// act's artifact server listens on the port --artifact-server-port names, and act needs a real
// number there: it hands http://<address>:<port> to the jobs. The scripts picked one, 34600 and
// up (run-pr.sh: 34700 + (pid % 50) * 100 + the workflow's number), and checked that nothing
// listened on it. That port lies in the kernel's ephemeral range (32768-60999 on the runners),
// from which the kernel gives ports to every connection and to every listener of port 0, act's
// own cache server among them (act 956776 listened on 36630 and on 38657, 20 December). Between
// the check and act's bind anything could take it: pull request 11137 on 20 December,
// foundation-gate on ci-runner-1, "listen tcp 127.0.0.1:39328: bind: address already in use"
// twice in one second, the workflow's seven jobs "did not run".
//
// Now the kernel assigns the port and the runner holds it until act has ended: ownci watch binds
// a socket to port 0 of every address with SO_REUSEADDR and never listens on it. While it is
// bound the kernel gives that port to no connection and to no other listener of port 0, and an
// explicit bind without SO_REUSEADDR fails; act's artifact server (Go's listener, SO_REUSEADDR)
// binds it. The scripts pass --artifact-server-port 0, and ownci watch puts the port there.

import (
	"fmt"
	"strconv"
	"strings"
	"syscall"
)

// reservePort asks the kernel for a TCP port free on every address and keeps it bound until
// release is called.
func reservePort() (int, func(), error) {
	fd, err := syscall.Socket(syscall.AF_INET, syscall.SOCK_STREAM|syscall.SOCK_CLOEXEC, 0)
	if err != nil {
		return 0, nil, err
	}
	release := func() { _ = syscall.Close(fd) }
	if err := syscall.SetsockoptInt(fd, syscall.SOL_SOCKET, syscall.SO_REUSEADDR, 1); err != nil {
		release()
		return 0, nil, err
	}
	if err := syscall.Bind(fd, &syscall.SockaddrInet4{}); err != nil {
		release()
		return 0, nil, err
	}
	sa, err := syscall.Getsockname(fd)
	if err != nil {
		release()
		return 0, nil, err
	}
	in, ok := sa.(*syscall.SockaddrInet4)
	if !ok || in.Port == 0 {
		release()
		return 0, nil, fmt.Errorf("the kernel gave no port")
	}
	return in.Port, release, nil
}

// reserveArtifactPort puts a reserved port where act's command line asks for port 0 of its
// artifact server (--artifact-server-port 0, or =0); other command lines stay as they are. The
// port stays reserved until release is called (when act has ended).
func reserveArtifactPort(args []string) ([]string, int, func(), error) {
	out := append([]string{}, args...)
	at := -1
	for i, a := range out {
		if a == "--artifact-server-port" && i+1 < len(out) && out[i+1] == "0" {
			at = i + 1
		} else if a == "--artifact-server-port=0" {
			at = i
		}
	}
	if at < 0 {
		return out, 0, func() {}, nil
	}
	port, release, err := reservePort()
	if err != nil {
		return nil, 0, nil, fmt.Errorf("no port for act's artifact server: %v", err)
	}
	if strings.HasPrefix(out[at], "--") {
		out[at] = "--artifact-server-port=" + strconv.Itoa(port)
	} else {
		out[at] = strconv.Itoa(port)
	}
	return out, port, release, nil
}
