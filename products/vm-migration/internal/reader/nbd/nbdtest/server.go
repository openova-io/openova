// Package nbdtest serves a byte slice as a read-only NBD export over a unix
// socket, for tests that read through the nbd client without nbdkit.
package nbdtest

import (
	"encoding/binary"
	"errors"
	"io"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"testing"
)

// Options shape the behaviour of a Server.
type Options struct {
	// Export is the name of the export; a client asking for another name is
	// refused.
	Export string
	// FailReads makes every read fail with EIO.
	FailReads bool
	// NoSize acknowledges NBD_OPT_GO without sending the export size.
	NoSize bool
	// HoldUntil holds every reply until this many reads are in flight at once,
	// or until the test ends; only a client that sends that many reaches it.
	HoldUntil int
}

// Server is a running fake NBD server.
type Server struct {
	// URI is the nbd+unix address of the export.
	URI  string
	data []byte
	opts Options
	ln   net.Listener
	// held is closed, once by release, when replies may go out.
	held    chan struct{}
	release sync.Once

	mu          sync.Mutex
	outstanding int
	maxOut      int
	disconnects int
	reads       int
}

// ToolsRequiredEnv names the variable that turns a missing tool from a skipped
// test into a failed one. The CI job sets it, so that no test of the copy path
// passes by not running.
const ToolsRequiredEnv = "VMCOPY_TOOLS_REQUIRED"

// NeedTool returns the path of the program name. When it is not installed
// the test is skipped, or fails when ToolsRequiredEnv is "1".
func NeedTool(t testing.TB, name string) string {
	t.Helper()
	p, err := exec.LookPath(name)
	if err == nil {
		return p
	}
	if os.Getenv(ToolsRequiredEnv) == "1" {
		t.Fatalf("%s is required (%s=1) but not installed: %v", name, ToolsRequiredEnv, err)
	}
	t.Skipf("%s is not installed; set %s=1 to fail instead", name, ToolsRequiredEnv)
	return ""
}

// Start serves data until the test ends.
func Start(t testing.TB, data []byte, o Options) *Server {
	t.Helper()
	dir, err := os.MkdirTemp("", "nbdtest")
	if err != nil {
		t.Fatal(err)
	}
	sock := filepath.Join(dir, "s")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	u := url.URL{Scheme: "nbd+unix", Path: "/" + o.Export, RawQuery: url.Values{"socket": {sock}}.Encode()}
	s := &Server{URI: u.String(), data: data, opts: o, ln: ln, held: make(chan struct{})}
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			wg.Add(1)
			go func() {
				defer wg.Done()
				s.serve(c)
			}()
		}
	}()
	t.Cleanup(func() {
		_ = ln.Close()
		s.release.Do(func() { close(s.held) })
		wg.Wait()
		_ = os.RemoveAll(dir)
	})
	return s
}

// MaxInFlight is the largest number of reads the server held at once.
func (s *Server) MaxInFlight() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.maxOut
}

// Disconnects counts the NBD_CMD_DISC requests the server received.
func (s *Server) Disconnects() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.disconnects
}

// Reads counts the read requests the server received.
func (s *Server) Reads() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.reads
}

func (s *Server) serve(c net.Conn) {
	defer func() { _ = c.Close() }()
	if err := s.negotiate(c); err != nil {
		return
	}
	var wmu sync.Mutex
	var replies sync.WaitGroup
	defer replies.Wait()
	for {
		var r [28]byte
		if _, err := io.ReadFull(c, r[:]); err != nil {
			return
		}
		typ := binary.BigEndian.Uint16(r[6:8])
		handle := binary.BigEndian.Uint64(r[8:16])
		off := binary.BigEndian.Uint64(r[16:24])
		n := uint64(binary.BigEndian.Uint32(r[24:28]))
		if binary.BigEndian.Uint32(r[0:4]) != 0x25609513 {
			return
		}
		s.mu.Lock()
		if typ == 2 {
			s.disconnects++
			s.mu.Unlock()
			return
		}
		s.reads++
		s.outstanding++
		s.maxOut = max(s.maxOut, s.outstanding)
		if s.outstanding >= s.opts.HoldUntil {
			s.release.Do(func() { close(s.held) })
		}
		s.mu.Unlock()
		replies.Add(1)
		go func() {
			defer replies.Done()
			<-s.held
			var errno uint32
			var payload []byte
			switch {
			case typ != 0:
				errno = 22
			case s.opts.FailReads:
				errno = 5
			case off > uint64(len(s.data)) || n > uint64(len(s.data))-off:
				errno = 22
			default:
				payload = s.data[off : off+n]
			}
			b := binary.BigEndian.AppendUint32(nil, 0x67446698)
			b = binary.BigEndian.AppendUint32(b, errno)
			b = binary.BigEndian.AppendUint64(b, handle)
			b = append(b, payload...)
			s.mu.Lock()
			s.outstanding--
			s.mu.Unlock()
			wmu.Lock()
			_, _ = c.Write(b)
			wmu.Unlock()
		}()
	}
}

func (s *Server) negotiate(c net.Conn) error {
	hello := binary.BigEndian.AppendUint64(nil, 0x4e42444d41474943)
	hello = binary.BigEndian.AppendUint64(hello, 0x49484156454f5054)
	hello = binary.BigEndian.AppendUint16(hello, 3) // fixed newstyle, no zeroes
	if _, err := c.Write(hello); err != nil {
		return err
	}
	var flags [4]byte
	if _, err := io.ReadFull(c, flags[:]); err != nil {
		return err
	}
	for {
		var h [16]byte
		if _, err := io.ReadFull(c, h[:]); err != nil {
			return err
		}
		opt := binary.BigEndian.Uint32(h[8:12])
		data := make([]byte, binary.BigEndian.Uint32(h[12:16]))
		if _, err := io.ReadFull(c, data); err != nil {
			return err
		}
		if opt != 7 {
			if err := reply(c, opt, 1<<31|1, nil); err != nil { // NBD_REP_ERR_UNSUP
				return err
			}
			continue
		}
		if len(data) < 6 {
			return errors.New("short NBD_OPT_GO")
		}
		nameLen := binary.BigEndian.Uint32(data[0:4])
		if int64(nameLen) > int64(len(data))-6 {
			return errors.New("bad NBD_OPT_GO name length")
		}
		if string(data[4:4+nameLen]) != s.opts.Export {
			if err := reply(c, opt, 1<<31|6, []byte("unknown export")); err != nil { // NBD_REP_ERR_UNKNOWN
				return err
			}
			continue
		}
		if !s.opts.NoSize {
			info := binary.BigEndian.AppendUint16(nil, 0) // NBD_INFO_EXPORT
			info = binary.BigEndian.AppendUint64(info, uint64(len(s.data)))
			info = binary.BigEndian.AppendUint16(info, 1|2) // has flags, read only
			if err := reply(c, opt, 3, info); err != nil {
				return err
			}
		}
		return reply(c, opt, 1, nil)
	}
}

func reply(c net.Conn, opt, typ uint32, data []byte) error {
	b := binary.BigEndian.AppendUint64(nil, 0x3e889045565a9)
	b = binary.BigEndian.AppendUint32(b, opt)
	b = binary.BigEndian.AppendUint32(b, typ)
	b = binary.BigEndian.AppendUint32(b, uint32(len(data))) // #nosec G115 -- the replies of this server are a few bytes
	b = append(b, data...)
	_, err := c.Write(b)
	return err
}
