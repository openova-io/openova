package frame

import (
	"fmt"
	"strconv"
)

// scanner walks the Guacamole protocol a byte at a time, as guacd writes a
// recording: each instruction is elements LENGTH.VALUE separated by commas
// and ended by a semicolon, the first element the opcode; LENGTH counts the
// value's code points, not its bytes. It keeps the opcode and the first
// argument, so a sync instruction gives its timestamp, and it keeps the set
// of the streams open at that point that a state of the player does not carry.
//
// What a state carries is read from the vendored player,
// core/controllers/access/web/guacamole-common-js/all.min.js: exportState
// (line 18) writes currentState, currentTimestamp and the layers, and
// importState (line 19) sets those and nothing else, so the client's input
// streams, its nested parsers and its objects are not in a state. A blob
// (line 26) or an end (line 30) of a stream the player was not told about is
// dropped. So a state cut while one of these is open draws differently from a
// full replay:
//   - img (line 31) and video (line 37) open a stream that draws on a layer:
//     tracked here, open from the img or video to the end of its stream;
//   - nest (line 33) keeps a part of an instruction in a nested parser: after
//     a nest no sync of the stream is clean;
//   - audio (line 25) opens a stream that draws nothing; argv (line 25),
//     clipboard (line 27), file (line 30) and pipe (line 33) open one only when
//     the client has a handler for it, and body (line 26) one only on an
//     object a filesystem handler opened; frame.html sets none of these
//     handlers, so none is drawn in a full replay either.
type scanner struct {
	state  int
	n      int // the length read so far, then the code points still to come
	digits int
	elem   int
	op     []byte
	arg    []byte
	// open is the set of the drawing streams open; unknown is true once one
	// cannot be told (an id that is not a plain number, a nest, or a stream
	// past maxOpen), and then no sync is clean to the end of the stream.
	open    map[int]struct{}
	unknown bool
}

const (
	stLen = iota
	stVal
)

// maxDigits bounds a length: no element of a recording is a billion code points.
const maxDigits = 9

// maxKept bounds what is kept of the opcode and the first argument.
const maxKept = 32

// maxOpen bounds the set of the open drawing streams; guacd keeps a few open
// at once.
const maxOpen = 1024

// step takes one byte. end is true on the semicolon that ends an instruction.
func (s *scanner) step(c byte) (end bool, err error) {
	if s.state == stLen {
		switch {
		case c >= '0' && c <= '9' && s.digits < maxDigits:
			s.n, s.digits = s.n*10+int(c-'0'), s.digits+1
			return false, nil
		case c == '.' && s.digits > 0:
			s.state, s.digits = stVal, 0
			return false, nil
		}
		return false, fmt.Errorf("byte %q where the length of an element is due", c)
	}
	if c&0xC0 == 0x80 { // a continuation byte: part of the code point it continues
		s.keep(c)
		return false, nil
	}
	if s.n > 0 {
		s.n--
		s.keep(c)
		return false, nil
	}
	switch c {
	case ',':
		s.state, s.elem = stLen, s.elem+1
		return false, nil
	case ';':
		s.track()
		return true, nil
	}
	return false, fmt.Errorf("byte %q where an element ends", c)
}

// track keeps the set of the open drawing streams at the end of an
// instruction.
func (s *scanner) track() {
	switch string(s.op) {
	case "img", "video":
		id, ok := streamID(s.arg)
		if !ok || len(s.open) >= maxOpen {
			s.unknown = true
			return
		}
		if s.open == nil {
			s.open = map[int]struct{}{}
		}
		s.open[id] = struct{}{}
	case "end":
		if id, ok := streamID(s.arg); ok {
			delete(s.open, id)
		}
	case "nest":
		s.unknown = true
	}
}

// streamID is the index of a stream written as a plain number, as guacd
// writes one; anything else is not told apart.
func streamID(b []byte) (int, bool) {
	if len(b) == 0 || len(b) > maxDigits {
		return 0, false
	}
	id := 0
	for _, c := range b {
		if c < '0' || c > '9' {
			return 0, false
		}
		id = id*10 + int(c-'0')
	}
	return id, true
}

// clean says whether a state cut here draws as a full replay does: no
// drawing stream is open and none is unknown.
func (s *scanner) clean() bool {
	return !s.unknown && len(s.open) == 0
}

func (s *scanner) keep(c byte) {
	switch {
	case s.elem == 0 && len(s.op) < maxKept:
		s.op = append(s.op, c)
	case s.elem == 1 && len(s.arg) < maxKept:
		s.arg = append(s.arg, c)
	}
}

// sync gives, after the end of an instruction, its timestamp if it is a sync.
func (s *scanner) sync() (int64, bool) {
	if string(s.op) != "sync" {
		return 0, false
	}
	ts, err := strconv.ParseInt(string(s.arg), 10, 64)
	return ts, err == nil && ts >= 0
}

// reset readies the scanner for the next instruction.
func (s *scanner) reset() {
	s.state, s.n, s.digits, s.elem, s.op, s.arg = stLen, 0, 0, 0, s.op[:0], s.arg[:0]
}
