package events

import (
	"bufio"
	"fmt"
	"net"
	"strings"
	"testing"
	"time"
)

// answerAsBroker speaks as much of the NATS protocol as a connection needs.
func answerAsBroker(c net.Conn) {
	_, _ = fmt.Fprint(c, `INFO {"server_id":"test","version":"2.15.4","proto":1,"headers":true,"max_payload":1048576}`+"\r\n")
	for in := bufio.NewScanner(c); in.Scan(); {
		if strings.HasPrefix(in.Text(), "PING") {
			_, _ = fmt.Fprint(c, "PONG\r\n")
		}
	}
}

// A lost connection that comes back gives one notice, and the first connection
// gives none.
func TestOnReconnect_OneNoticeWhenTheBrokerIsBack(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	accepted := make(chan net.Conn, 10)
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			accepted <- c
			go answerAsBroker(c)
		}
	}()
	conn, err := ConnectNATS("nats://" + l.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(conn.nc.Close)
	notices := make(chan struct{}, 10)
	conn.OnReconnect(func() { notices <- struct{}{} })
	if len(notices) != 0 {
		t.Error("a notice before the connection was lost")
	}
	_ = (<-accepted).Close()
	select {
	case <-notices:
	case <-time.After(30 * time.Second):
		t.Fatal("the broker is back and nobody was told")
	}
	if n := len(notices); n != 0 {
		t.Errorf("%d more notices of one return", n)
	}
}
