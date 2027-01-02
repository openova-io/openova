// Command wireread is the traffic and the eye of ipsec-path-test.sh.
//
//	wireread serve ADDR                 answers every request with a body that repeats one known text
//	wireread fetch URL                  one GET in 5 seconds; exit 1 unless the whole body came
//	wireread capture IFACE SECONDS A B  reads every frame this machine SENDS on IFACE and counts them
//
// capture reads sent frames only: a received ESP packet is seen a second time
// after the kernel has decrypted it, and was never on the wire like that.
// A frame is counted once, as the first of these that holds:
//
//	readable  it holds the known text;
//	inner     it is an IPv4 packet between the addresses A and B (the Pods): its
//	          payload may be unknown, its addresses and ports are in the clear;
//	esp       it is an IPsec packet;
//	other     anything else.
package main

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strconv"
	"syscall"
	"time"
)

const (
	text     = "this-line-is-readable-on-the-wire;"
	bodySize = 65536
)

var body = bytes.Repeat([]byte(text), bodySize/len(text)+1)[:bodySize]

type counts struct{ readable, inner, esp, other int }

// count files one Ethernet frame.
func (c *counts) count(frame []byte, a, b [4]byte) {
	var proto byte
	var pods bool
	if len(frame) >= 34 && frame[12] == 0x08 && frame[13] == 0x00 && frame[14]>>4 == 4 {
		proto = frame[23]
		src, dst := [4]byte(frame[26:30]), [4]byte(frame[30:34])
		pods = src == a && dst == b || src == b && dst == a
	}
	switch {
	case bytes.Contains(frame, []byte(text)):
		c.readable++
	case pods:
		c.inner++
	case proto == syscall.IPPROTO_ESP:
		c.esp++
	default:
		c.other++
	}
}

func (c counts) line(lost uint32) string {
	return fmt.Sprintf("capture readable=%d inner=%d esp=%d other=%d lost=%d", c.readable, c.inner, c.esp, c.other, lost)
}

func capture(iface string, d time.Duration, a, b [4]byte) (string, error) {
	dev, err := net.InterfaceByName(iface)
	if err != nil {
		return "", err
	}
	const all = syscall.ETH_P_ALL<<8 | syscall.ETH_P_ALL>>8 // network byte order
	fd, err := syscall.Socket(syscall.AF_PACKET, syscall.SOCK_RAW|syscall.SOCK_CLOEXEC, all&0xffff)
	if err != nil {
		return "", err
	}
	defer func() { _ = syscall.Close(fd) }()
	// The whole test sends far less than this, so a slow reader loses nothing;
	// what is lost all the same is counted by the kernel and printed.
	if err := syscall.SetsockoptInt(fd, syscall.SOL_SOCKET, syscall.SO_RCVBUFFORCE, 64<<20); err != nil {
		return "", err
	}
	if err := syscall.SetsockoptTimeval(fd, syscall.SOL_SOCKET, syscall.SO_RCVTIMEO, &syscall.Timeval{Usec: 200_000}); err != nil {
		return "", err
	}
	if err := syscall.Bind(fd, &syscall.SockaddrLinklayer{Protocol: all & 0xffff, Ifindex: dev.Index}); err != nil {
		return "", err
	}
	fmt.Println("reading")
	var c counts
	buf := make([]byte, 1<<18)
	for end := time.Now().Add(d); time.Now().Before(end); {
		n, from, err := syscall.Recvfrom(fd, buf, 0)
		if errors.Is(err, syscall.EAGAIN) || errors.Is(err, syscall.EINTR) {
			continue
		}
		if err != nil {
			return "", err
		}
		if ll, ok := from.(*syscall.SockaddrLinklayer); ok && ll.Pkttype == syscall.PACKET_OUTGOING {
			c.count(buf[:n], a, b)
		}
	}
	const packetStatistics = 6 // struct tpacket_stats: frames, lost
	lost, err := syscall.GetsockoptIPMreq(fd, syscall.SOL_PACKET, packetStatistics)
	if err != nil {
		return "", err
	}
	v := lost.Interface
	return c.line(uint32(v[0]) | uint32(v[1])<<8 | uint32(v[2])<<16 | uint32(v[3])<<24), nil
}

func fetch(url string) error {
	// A connection of its own each time, as a new client has.
	client := http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{DisableKeepAlives: true}}
	resp, err := client.Get(url)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	got, err := io.ReadAll(resp.Body)
	if err != nil {
		return err
	}
	if !bytes.Equal(got, body) {
		return fmt.Errorf("%d bytes came, not the %d that were sent", len(got), len(body))
	}
	return nil
}

func run(args []string) error {
	switch {
	case len(args) == 2 && args[0] == "serve":
		srv := http.Server{Addr: args[1], ReadHeaderTimeout: 5 * time.Second,
			Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(body) })}
		return srv.ListenAndServe()
	case len(args) == 2 && args[0] == "fetch":
		return fetch(args[1])
	case len(args) == 5 && args[0] == "capture":
		seconds, err := strconv.Atoi(args[2])
		a, b := net.ParseIP(args[3]).To4(), net.ParseIP(args[4]).To4()
		if err != nil || seconds < 1 || a == nil || b == nil {
			return errors.New("capture needs a number of seconds and two IPv4 addresses")
		}
		line, err := capture(args[1], time.Duration(seconds)*time.Second, [4]byte(a), [4]byte(b))
		if err == nil {
			fmt.Println(line)
		}
		return err
	}
	return errors.New("usage: wireread serve ADDR | fetch URL | capture IFACE SECONDS A B")
}

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "wireread:", err)
		os.Exit(1)
	}
}
