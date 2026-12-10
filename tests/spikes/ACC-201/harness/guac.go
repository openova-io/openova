package main

// A minimal Guacamole protocol client: enough to open an SSH connection through guacd,
// send key events and answer sync, so that guacd writes a screen recording with keys
// and a typescript for a scripted session.

import (
	"bufio"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

type guacConn struct {
	c  net.Conn
	r  *bufio.Reader
	mu sync.Mutex
}

func encode(op string, args ...string) string {
	var b strings.Builder
	el := func(s string) {
		b.WriteString(strconv.Itoa(utf8.RuneCountInString(s)))
		b.WriteByte('.')
		b.WriteString(s)
	}
	el(op)
	for _, a := range args {
		b.WriteByte(',')
		el(a)
	}
	b.WriteByte(';')
	return b.String()
}

// readInstruction parses one instruction from a Guacamole stream.
func readInstruction(r *bufio.Reader) ([]string, error) {
	var out []string
	for {
		var n int
		for {
			ch, _, err := r.ReadRune()
			if err != nil {
				return nil, err
			}
			if ch == '.' {
				break
			}
			if ch < '0' || ch > '9' {
				return nil, fmt.Errorf("bad length byte %q", ch)
			}
			n = n*10 + int(ch-'0')
		}
		var b strings.Builder
		for i := 0; i < n; i++ {
			ch, _, err := r.ReadRune()
			if err != nil {
				return nil, err
			}
			b.WriteRune(ch)
		}
		out = append(out, b.String())
		term, _, err := r.ReadRune()
		if err != nil {
			return nil, err
		}
		if term == ';' {
			return out, nil
		}
		if term != ',' {
			return nil, fmt.Errorf("bad terminator %q", term)
		}
	}
}

func (g *guacConn) send(op string, args ...string) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	_, err := io.WriteString(g.c, encode(op, args...))
	return err
}

func dialGuacd(addr string, params map[string]string) (*guacConn, error) {
	c, err := net.DialTimeout("tcp", addr, 5*time.Second)
	if err != nil {
		return nil, err
	}
	g := &guacConn{c: c, r: bufio.NewReaderSize(c, 1<<16)}
	if err := g.send("select", "ssh"); err != nil {
		return nil, err
	}
	args, err := readInstruction(g.r)
	if err != nil {
		return nil, err
	}
	if len(args) == 0 || args[0] != "args" {
		return nil, fmt.Errorf("expected args, got %v", args)
	}
	g.send("size", "1024", "768", "96")
	g.send("audio")
	g.send("video")
	g.send("image", "image/png", "image/jpeg")
	g.send("timezone", "UTC")
	vals := make([]string, 0, len(args)-1)
	for i, name := range args[1:] {
		if i == 0 && strings.HasPrefix(name, "VERSION_") {
			vals = append(vals, name)
			continue
		}
		vals = append(vals, params[name])
	}
	if err := g.send("connect", vals...); err != nil {
		return nil, err
	}
	for {
		ins, err := readInstruction(g.r)
		if err != nil {
			return nil, err
		}
		if ins[0] == "ready" {
			return g, nil
		}
		if ins[0] == "error" {
			return nil, fmt.Errorf("guacd error: %v", ins)
		}
	}
}

// pump answers sync until the connection ends; it returns when the stream closes.
func (g *guacConn) pump(done chan<- error) {
	for {
		ins, err := readInstruction(g.r)
		if err != nil {
			done <- err
			return
		}
		switch ins[0] {
		case "sync":
			if len(ins) > 1 {
				g.send("sync", ins[1])
			}
		case "disconnect":
			done <- nil
			return
		case "error":
			done <- fmt.Errorf("guacd error: %v", ins)
			return
		}
	}
}

func (g *guacConn) key(sym int, pressed bool) error {
	p := "0"
	if pressed {
		p = "1"
	}
	return g.send("key", strconv.Itoa(sym), p)
}
