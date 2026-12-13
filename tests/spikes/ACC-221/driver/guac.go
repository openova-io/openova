package main

// The Guacamole protocol as the access agent speaks it to guacd: select, args, the client
// capabilities, connect with the values in the order guacd asked for them, then the
// display stream (each sync is answered).

import (
	"bufio"
	"fmt"
	"net"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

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

func readInstruction(r *bufio.Reader) ([]string, error) {
	var out []string
	for {
		ls, err := r.ReadString('.')
		if err != nil {
			return nil, err
		}
		n, err := strconv.Atoi(strings.TrimSpace(strings.TrimSuffix(ls, ".")))
		if err != nil {
			return nil, fmt.Errorf("bad length %q", ls)
		}
		var sb strings.Builder
		for i := 0; i < n; i++ {
			ru, _, err := r.ReadRune()
			if err != nil {
				return nil, err
			}
			sb.WriteRune(ru)
		}
		out = append(out, sb.String())
		sep, err := r.ReadByte()
		if err != nil {
			return nil, err
		}
		if sep == ';' {
			return out, nil
		}
	}
}

type guacResult struct {
	args            []string
	ready           bool
	errMsg, errCode string
	ops             map[string]int
	width, height   string
	firstSync       time.Duration
}

func (g guacResult) opsLine() string {
	var keys []string
	for k := range g.ops {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var parts []string
	for _, k := range keys {
		parts = append(parts, fmt.Sprintf("%s=%d", k, g.ops[k]))
	}
	return strings.Join(parts, " ")
}

// guacRDP opens an rdp connection through guacd and watches the stream for the given time.
// With argsOnly it stops after guacd's args reply (the list of parameters it accepts).
func guacRDP(params map[string]string, watch time.Duration, argsOnly bool) (guacResult, error) {
	res := guacResult{ops: map[string]int{}}
	conn, err := net.DialTimeout("tcp", "127.0.0.1:4822", 5*time.Second)
	if err != nil {
		return res, err
	}
	defer conn.Close()
	r := bufio.NewReaderSize(conn, 1<<16)
	send := func(op string, a ...string) error {
		_, err := conn.Write([]byte(encode(op, a...)))
		return err
	}
	_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
	if err := send("select", "rdp"); err != nil {
		return res, err
	}
	in, err := readInstruction(r)
	if err != nil {
		return res, err
	}
	if len(in) == 0 || in[0] != "args" {
		return res, fmt.Errorf("expected args, got %v", in)
	}
	res.args = in[1:]
	if argsOnly {
		return res, nil
	}
	_ = send("size", "1024", "768", "96")
	_ = send("audio")
	_ = send("video")
	_ = send("image", "image/png", "image/jpeg")
	_ = send("timezone", "UTC")
	var vals []string
	for i, name := range res.args {
		if i == 0 && strings.HasPrefix(name, "VERSION_") {
			vals = append(vals, name)
			continue
		}
		vals = append(vals, params[name])
	}
	if err := send("connect", vals...); err != nil {
		return res, err
	}
	start := time.Now()
	deadline := start.Add(watch)
	_ = conn.SetDeadline(deadline)
	for time.Now().Before(deadline) {
		in, err := readInstruction(r)
		if err != nil {
			break
		}
		res.ops[in[0]]++
		switch in[0] {
		case "ready":
			res.ready = true
		case "error":
			if len(in) > 2 {
				res.errMsg, res.errCode = in[1], in[2]
			}
			return res, nil
		case "sync":
			if res.firstSync == 0 {
				res.firstSync = time.Since(start)
			}
			if len(in) > 1 {
				_ = send("sync", in[1])
			}
		case "size":
			if len(in) >= 4 && in[1] == "0" {
				res.width, res.height = in[2], in[3]
			}
		case "disconnect":
			return res, nil
		}
	}
	_ = send("disconnect")
	return res, nil
}
