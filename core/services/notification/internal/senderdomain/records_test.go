package senderdomain

import (
	"bytes"
	"context"
	"encoding/binary"
	"net"
	"testing"
	"time"
)

// nameServer answers every question over UDP with one code and the given TXT
// values, or not at all when the code is negative.
func nameServer(t *testing.T, code int, values ...string) *net.Resolver {
	t.Helper()
	server, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = server.Close() })
	go func() {
		buffer := make([]byte, 1500)
		for {
			n, from, err := server.ReadFrom(buffer)
			if err != nil {
				return
			}
			end := bytes.IndexByte(buffer[12:n], 0)
			if code < 0 || end < 0 {
				continue
			}
			answer := append([]byte{buffer[0], buffer[1], 0x85, 0x80 | byte(code), 0, 1, 0, byte(len(values)), 0, 0, 0, 0},
				buffer[12:12+end+5]...)
			for _, value := range values {
				answer = append(answer, 0xc0, 12, 0, 16, 0, 1, 0, 0, 0, 60)
				answer = binary.BigEndian.AppendUint16(answer, uint16(len(value)+1)) //nolint:gosec // a short text of this test
				answer = append(append(answer, byte(len(value))), value...)
			}
			_, _ = server.WriteTo(answer, from)
		}
	}()
	return &net.Resolver{PreferGo: true, Dial: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "udp", server.LocalAddr().String())
	}}
}

// What the resolver of the service makes of each answer: only an answer about
// the record counts as one; a server that fails or refuses says nothing.
func TestOnlyAnAnswerCountsAsOne(t *testing.T) {
	const record = "v=DKIM1; k=rsa; p=abc"
	for name, tc := range map[string]struct {
		code   int
		values []string
		want   string
	}{
		"the record":         {0, []string{record}, Found},
		"another record":     {0, []string{"v=DKIM1; k=rsa; p=abd"}, Different},
		"no such name":       {3, nil, Missing},
		"a name without TXT": {0, nil, Missing},
		"the server fails":   {2, nil, Unread},
		"the server refuses": {5, nil, Unread},
		"silence":            {-1, nil, Unread},
	} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			if got := lookup(ctx, nameServer(t, tc.code, tc.values...), "s._domainkey.mail.example.com", sameKey(record)); got != tc.want {
				t.Errorf("%s, want %s", got, tc.want)
			}
		})
	}
}
