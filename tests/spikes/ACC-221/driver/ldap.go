package main

// An LDAPS simple bind written by hand (BER), to check whether a directory password works.

import (
	"bufio"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"time"
)

func tlv(tag byte, v []byte) []byte {
	l := len(v)
	var lb []byte
	switch {
	case l < 0x80:
		lb = []byte{byte(l)}
	case l < 0x100:
		lb = []byte{0x81, byte(l)}
	default:
		lb = []byte{0x82, byte(l >> 8), byte(l)}
	}
	out := append([]byte{tag}, lb...)
	return append(out, v...)
}

func cat(parts ...[]byte) []byte {
	var out []byte
	for _, p := range parts {
		out = append(out, p...)
	}
	return out
}

func readTLV(r *bufio.Reader) (byte, []byte, error) {
	tag, err := r.ReadByte()
	if err != nil {
		return 0, nil, err
	}
	l0, err := r.ReadByte()
	if err != nil {
		return 0, nil, err
	}
	n := int(l0)
	if l0&0x80 != 0 {
		n = 0
		for i := 0; i < int(l0&0x7f); i++ {
			b, err := r.ReadByte()
			if err != nil {
				return 0, nil, err
			}
			n = n<<8 | int(b)
		}
	}
	v := make([]byte, n)
	_, err = io.ReadFull(r, v)
	return tag, v, err
}

func splitTLV(b []byte) (byte, []byte, []byte, error) {
	if len(b) < 2 {
		return 0, nil, nil, errors.New("short")
	}
	tag, l0 := b[0], int(b[1])
	i := 2
	if l0&0x80 != 0 {
		k := l0 & 0x7f
		l0 = 0
		for j := 0; j < k; j++ {
			l0 = l0<<8 | int(b[i+j])
		}
		i += k
	}
	if i+l0 > len(b) {
		return 0, nil, nil, errors.New("truncated")
	}
	return tag, b[i : i+l0], b[i+l0:], nil
}

// ldapBind returns the LDAP result code (0 success, 49 invalid credentials) and the
// server's diagnostic message.
func ldapBind(name, pw string) (int, string) {
	d := &net.Dialer{Timeout: 5 * time.Second}
	conn, err := tls.DialWithDialer(d, "tcp", "127.0.0.1:636", &tls.Config{InsecureSkipVerify: true})
	if err != nil {
		return -1, err.Error()
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
	bind := tlv(0x60, cat(tlv(0x02, []byte{3}), tlv(0x04, []byte(name)), tlv(0x80, []byte(pw))))
	if _, err := conn.Write(tlv(0x30, cat(tlv(0x02, []byte{1}), bind))); err != nil {
		return -1, err.Error()
	}
	_, msg, err := readTLV(bufio.NewReader(conn))
	if err != nil {
		return -1, err.Error()
	}
	_, _, rest, err := splitTLV(msg) // messageID
	if err != nil {
		return -1, err.Error()
	}
	tag, resp, _, err := splitTLV(rest)
	if err != nil || tag != 0x61 {
		return -1, "not a bind response"
	}
	_, code, rest, err := splitTLV(resp)
	if err != nil {
		return -1, err.Error()
	}
	c := 0
	for _, b := range code {
		c = c<<8 | int(b)
	}
	_, _, rest, _ = splitTLV(rest) // matchedDN
	_, diag, _, _ := splitTLV(rest)
	return c, string(diag)
}
