// Package nbd is a read-only client of the Network Block Device protocol: the
// fixed newstyle handshake with NBD_OPT_GO, then NBD_CMD_READ requests with
// simple replies, several in flight on one connection. It is written in Go
// rather than bound to libnbd so that the module builds, vets and lints
// without a C library of a matching version on the machine.
//
// The protocol is the one of
// https://github.com/NetworkBlockDevice/nbd/blob/master/doc/proto.md.
package nbd

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"strings"
	"sync"
)

// Protocol constants.
const (
	nbdMagic         = 0x4e42444d41474943 // "NBDMAGIC"
	optMagic         = 0x49484156454f5054 // "IHAVEOPT"
	optReplyMagic    = 0x3e889045565a9
	requestMagic     = 0x25609513
	simpleReplyMagic = 0x67446698

	flagFixedNewstyle = 1 << 0
	flagNoZeroes      = 1 << 1

	optGo        = 7
	repAck       = 1
	repInfo      = 3
	repErrorBit  = 1 << 31
	infoExport   = 0
	cmdRead      = 0
	cmdDisc      = 2
	defaultPort  = "10809"
	maxOptReply  = 64 << 10
	maxExportLen = 4096
)

// MaxRead is the largest read ReadAt sends as one request; a longer read is
// split.
const MaxRead = 4 << 20

// Client is a read-only connection to one export. ReadAt may be called from
// several goroutines; their requests share the connection.
type Client struct {
	conn net.Conn
	size int64

	wmu sync.Mutex // serialises requests on the connection

	mu      sync.Mutex // guards pending, next and err
	pending map[uint64]*call
	next    uint64
	err     error

	inflight chan struct{}
	done     chan struct{}
}

type call struct {
	buf []byte
	ch  chan error
}

// Address is the parsed form of an NBD URI.
type Address struct {
	Network string // "unix" or "tcp"
	Addr    string
	Export  string
}

// ParseURI reads nbd+unix:///<export>?socket=<path> and
// nbd://<host>[:<port>]/<export>.
func ParseURI(uri string) (Address, error) {
	u, err := url.Parse(uri)
	if err != nil {
		return Address{}, fmt.Errorf("nbd: uri %q: %w", uri, err)
	}
	export := strings.TrimPrefix(u.Path, "/")
	switch u.Scheme {
	case "nbd+unix":
		sock := u.Query().Get("socket")
		if sock == "" || u.Host != "" {
			return Address{}, fmt.Errorf("nbd: uri %q: nbd+unix needs an empty host and a socket parameter", uri)
		}
		return Address{Network: "unix", Addr: sock, Export: export}, nil
	case "nbd":
		if u.Hostname() == "" {
			return Address{}, fmt.Errorf("nbd: uri %q has no host", uri)
		}
		port := u.Port()
		if port == "" {
			port = defaultPort
		}
		return Address{Network: "tcp", Addr: net.JoinHostPort(u.Hostname(), port), Export: export}, nil
	}
	return Address{}, fmt.Errorf("nbd: uri %q: scheme %q is not nbd or nbd+unix", uri, u.Scheme)
}

// Dial connects to the export of uri and negotiates it. The context bounds the
// connection and the handshake; inflight is how many reads may wait for a
// reply at once (at least 1).
func Dial(ctx context.Context, uri string, inflight int) (*Client, error) {
	a, err := ParseURI(uri)
	if err != nil {
		return nil, err
	}
	if len(a.Export) > maxExportLen {
		return nil, fmt.Errorf("nbd: export name of %d bytes is longer than %d", len(a.Export), maxExportLen)
	}
	var d net.Dialer
	conn, err := d.DialContext(ctx, a.Network, a.Addr)
	if err != nil {
		return nil, fmt.Errorf("nbd: dial %s: %w", a.Addr, err)
	}
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	size, err := handshake(conn, a.Export)
	if !stop() {
		err = errors.Join(err, ctx.Err())
	}
	if err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("nbd: handshake with %s: %w", a.Addr, err)
	}
	if inflight < 1 {
		inflight = 1
	}
	c := &Client{
		conn:     conn,
		size:     size,
		pending:  map[uint64]*call{},
		inflight: make(chan struct{}, inflight),
		done:     make(chan struct{}),
	}
	go c.readReplies()
	return c, nil
}

func handshake(rw io.ReadWriter, export string) (int64, error) {
	var hello [18]byte
	if _, err := io.ReadFull(rw, hello[:]); err != nil {
		return 0, fmt.Errorf("read greeting: %w", err)
	}
	if binary.BigEndian.Uint64(hello[0:8]) != nbdMagic || binary.BigEndian.Uint64(hello[8:16]) != optMagic {
		return 0, errors.New("the server is not a newstyle NBD server")
	}
	serverFlags := binary.BigEndian.Uint16(hello[16:18])
	if serverFlags&flagFixedNewstyle == 0 {
		return 0, errors.New("the server does not offer the fixed newstyle handshake")
	}
	clientFlags := uint32(flagFixedNewstyle)
	if serverFlags&flagNoZeroes != 0 {
		clientFlags |= flagNoZeroes
	}
	name := []byte(export)
	msg := make([]byte, 0, 4+16+4+len(name)+2)
	msg = binary.BigEndian.AppendUint32(msg, clientFlags)
	msg = binary.BigEndian.AppendUint64(msg, optMagic)
	msg = binary.BigEndian.AppendUint32(msg, optGo)
	msg = binary.BigEndian.AppendUint32(msg, uint32(4+len(name)+2)) // #nosec G115 -- the name is at most maxExportLen bytes
	msg = binary.BigEndian.AppendUint32(msg, uint32(len(name)))     // #nosec G115 -- the name is at most maxExportLen bytes
	msg = append(msg, name...)
	msg = binary.BigEndian.AppendUint16(msg, 0) // no information requests
	if _, err := rw.Write(msg); err != nil {
		return 0, fmt.Errorf("send NBD_OPT_GO: %w", err)
	}
	size := int64(-1)
	for {
		var h [20]byte
		if _, err := io.ReadFull(rw, h[:]); err != nil {
			return 0, fmt.Errorf("read option reply: %w", err)
		}
		if binary.BigEndian.Uint64(h[0:8]) != optReplyMagic {
			return 0, errors.New("option reply with a wrong magic")
		}
		typ := binary.BigEndian.Uint32(h[12:16])
		n := binary.BigEndian.Uint32(h[16:20])
		if n > maxOptReply {
			return 0, fmt.Errorf("option reply of %d bytes", n)
		}
		data := make([]byte, n)
		if _, err := io.ReadFull(rw, data); err != nil {
			return 0, fmt.Errorf("read option reply data: %w", err)
		}
		switch {
		case typ&repErrorBit != 0:
			return 0, fmt.Errorf("export %q refused (reply %#x): %s", export, typ, data)
		case typ == repInfo && len(data) >= 12 && binary.BigEndian.Uint16(data[0:2]) == infoExport:
			s := binary.BigEndian.Uint64(data[2:10])
			if s > 1<<62 {
				return 0, fmt.Errorf("export size %d", s)
			}
			size = int64(s)
		case typ == repAck:
			if size < 0 {
				return 0, errors.New("the server acknowledged NBD_OPT_GO without the export size")
			}
			return size, nil
		}
	}
}

// Size is the size of the export in bytes.
func (c *Client) Size() int64 { return c.size }

// ReadAt reads len(p) bytes at off. It follows io.ReaderAt: a read that
// reaches past the end of the export returns the bytes before the end and
// io.EOF.
func (c *Client) ReadAt(p []byte, off int64) (int, error) {
	if off < 0 {
		return 0, fmt.Errorf("nbd: read at negative offset %d", off)
	}
	if off >= c.size {
		return 0, io.EOF
	}
	want := p
	if int64(len(p)) > c.size-off {
		want = p[:c.size-off]
	}
	n := 0
	for n < len(want) {
		chunk := want[n:min(len(want), n+MaxRead)]
		if err := c.read(chunk, off+int64(n)); err != nil {
			return n, err
		}
		n += len(chunk)
	}
	if len(want) < len(p) {
		return n, io.EOF
	}
	return n, nil
}

func (c *Client) read(buf []byte, off int64) error {
	select {
	case c.inflight <- struct{}{}:
	case <-c.done:
		return c.failure()
	}
	defer func() { <-c.inflight }()
	cl := &call{buf: buf, ch: make(chan error, 1)}
	c.mu.Lock()
	if c.err != nil {
		c.mu.Unlock()
		return c.err
	}
	c.next++
	handle := c.next
	c.pending[handle] = cl
	c.mu.Unlock()

	req := request(cmdRead, handle, off, len(buf))
	c.wmu.Lock()
	_, err := c.conn.Write(req)
	c.wmu.Unlock()
	if err != nil {
		c.fail(fmt.Errorf("nbd: send read: %w", err))
	}
	return <-cl.ch
}

// request encodes a request; off is never negative and n is at most MaxRead.
func request(typ uint16, handle uint64, off int64, n int) []byte {
	b := make([]byte, 0, 28)
	b = binary.BigEndian.AppendUint32(b, requestMagic)
	b = binary.BigEndian.AppendUint16(b, 0)
	b = binary.BigEndian.AppendUint16(b, typ)
	b = binary.BigEndian.AppendUint64(b, handle)
	b = binary.BigEndian.AppendUint64(b, uint64(off)) // #nosec G115 -- ReadAt refuses a negative offset
	b = binary.BigEndian.AppendUint32(b, uint32(n))   // #nosec G115 -- at most MaxRead
	return b
}

func (c *Client) readReplies() {
	for {
		var h [16]byte
		if _, err := io.ReadFull(c.conn, h[:]); err != nil {
			c.fail(fmt.Errorf("nbd: read reply: %w", err))
			return
		}
		if binary.BigEndian.Uint32(h[0:4]) != simpleReplyMagic {
			c.fail(errors.New("nbd: reply with a wrong magic"))
			return
		}
		errno := binary.BigEndian.Uint32(h[4:8])
		handle := binary.BigEndian.Uint64(h[8:16])
		c.mu.Lock()
		cl := c.pending[handle]
		delete(c.pending, handle)
		c.mu.Unlock()
		if cl == nil {
			c.fail(fmt.Errorf("nbd: reply to unknown request %d", handle))
			return
		}
		if errno != 0 {
			cl.ch <- fmt.Errorf("nbd: the server failed the read with error %d", errno)
			continue
		}
		if _, err := io.ReadFull(c.conn, cl.buf); err != nil {
			err = fmt.Errorf("nbd: read reply data: %w", err)
			cl.ch <- err
			c.fail(err)
			return
		}
		cl.ch <- nil
	}
}

// fail ends the connection with err and gives it to every waiting read.
func (c *Client) fail(err error) {
	c.end(err)
	_ = c.conn.Close()
}

// end records err as the end of the client unless it has already ended,
// gives it to every waiting read and reports whether this call ended it.
func (c *Client) end(err error) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.err != nil {
		return false
	}
	c.err = err
	for h, cl := range c.pending {
		cl.ch <- err
		delete(c.pending, h)
	}
	close(c.done)
	return true
}

func (c *Client) failure() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.err
}

// Close sends NBD_CMD_DISC and closes the connection. Reads still waiting
// return an error. The client is marked closed before the request is sent:
// the server then hangs up, and a read must still report the close, not the
// hang-up.
func (c *Client) Close() error {
	var werr error
	if c.end(errors.New("nbd: client closed")) {
		c.wmu.Lock()
		_, werr = c.conn.Write(request(cmdDisc, 0, 0, 0))
		c.wmu.Unlock()
	}
	_ = c.conn.Close()
	if werr != nil && !errors.Is(werr, net.ErrClosed) {
		return fmt.Errorf("nbd: send disconnect: %w", werr)
	}
	return nil
}
