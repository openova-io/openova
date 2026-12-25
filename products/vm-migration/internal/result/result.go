// Package result is the report a vmcopy command leaves when it ends: one JSON
// document written to the termination log of its container, from where the
// kubelet copies it into the Pod status for the controller to read.
package result

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// Schema names the version of the document.
const Schema = "openova.io/vmcopy-result/v1"

// MaxBytes is the most the kubelet reads of a termination log.
const MaxBytes = 4096

// MaxMessage is the most runes an error message keeps.
const MaxMessage = 500

// Reason says why a command failed. The controller decides on the reason;
// the message is for people.
type Reason string

// The reasons.
const (
	LoginFailed               Reason = "LoginFailed"
	ThumbprintMismatch        Reason = "ThumbprintMismatch"
	SnapshotFailed            Reason = "SnapshotFailed"
	LibraryVersionUnsupported Reason = "LibraryVersionUnsupported"
	LibraryLoadFailed         Reason = "LibraryLoadFailed"
	ReadFailed                Reason = "ReadFailed"
	WriteFailed               Reason = "WriteFailed"
	ChecksumMismatch          Reason = "ChecksumMismatch"
	ConversionFailed          Reason = "ConversionFailed"
	GuestUnsupported          Reason = "GuestUnsupported"
	NotFencedByOwner          Reason = "NotFencedByOwner"
	FenceRecordMissing        Reason = "FenceRecordMissing"
	Timeout                   Reason = "Timeout"
)

// Unreached says the reason is that the source or its provider could not be
// read or did not end in time: no verdict on what the command was to do.
// The reasons of a probe are in package probe.
func Unreached(r Reason) bool {
	return r == ReadFailed || r == Timeout
}

// Result is the document.
type Result struct {
	Schema  string `json:"schema"`
	Command string `json:"command"`
	VM      string `json:"vm,omitempty"`
	Cycle   *int   `json:"cycle,omitempty"`
	OK      bool   `json:"ok"`
	// SnapshotRemoved says whether the snapshot the command took is gone;
	// absent when it took none.
	SnapshotRemoved *bool   `json:"snapshotRemoved,omitempty"`
	Seconds         float64 `json:"seconds"`
	Disks           []Disk  `json:"disks"`
	// Data is what a command reports beyond the copy, such as the findings
	// of a conversion.
	Data  json.RawMessage `json:"data,omitempty"`
	Error *Error          `json:"error,omitempty"`
}

// Disk is the outcome of one disk.
type Disk struct {
	Key int32 `json:"key"`
	// ChangeID marks the state of the disk the copy reached; the next cycle
	// copies the changes since it.
	ChangeID    string `json:"changeId"`
	BytesCopied int64  `json:"bytesCopied"`
	// Areas is how many areas were copied; it is left out when the
	// document would not fit otherwise.
	Areas int `json:"areas,omitempty"`
	// FullResync says every byte of the target was written, zeros too: the
	// disk was given without since and without fresh=true, or the source
	// rejected its change identifier. It is false when only changed areas
	// were written, or with fresh=true (a volume just created that reads as
	// zeros), when only the allocated areas were and chunks of zeros skipped.
	FullResync bool `json:"fullResync"`
}

// Error is why the command failed.
type Error struct {
	Reason  Reason `json:"reason"`
	Message string `json:"message"`
}

// Fail returns the error of reason with the message cut to MaxMessage runes
// of valid UTF-8.
func Fail(reason Reason, message string) *Error {
	m := strings.ToValidUTF8(message, "�")
	if r := []rune(m); len(r) > MaxMessage {
		m = string(r[:MaxMessage-1]) + "…"
	}
	return &Error{Reason: reason, Message: m}
}

// Encode returns the document as JSON of at most MaxBytes. When it is
// longer, the area counts are dropped; when it is still longer, it fails.
func Encode(r Result) ([]byte, error) {
	r.Schema = Schema
	if r.Disks == nil {
		r.Disks = []Disk{}
	}
	if r.Error != nil {
		r.Error = Fail(r.Error.Reason, r.Error.Message)
	}
	b, err := json.Marshal(r)
	if err != nil {
		return nil, fmt.Errorf("result: %w", err)
	}
	if len(b) <= MaxBytes {
		return b, nil
	}
	disks := make([]Disk, len(r.Disks))
	for i, d := range r.Disks {
		d.Areas = 0
		disks[i] = d
	}
	r.Disks = disks
	if b, err = json.Marshal(r); err != nil {
		return nil, fmt.Errorf("result: %w", err)
	}
	if len(b) > MaxBytes {
		return nil, fmt.Errorf("result: the document is %d bytes, more than the %d of a termination log", len(b), MaxBytes)
	}
	return b, nil
}

// Write writes the document to path, the termination log of the container.
func Write(path string, r Result) error {
	b, err := Encode(r)
	if err != nil {
		return err
	}
	if path == "" {
		return errors.New("result: no file to write to")
	}
	if err := os.WriteFile(filepath.Clean(path), b, 0o600); err != nil {
		return fmt.Errorf("result: %w", err)
	}
	return nil
}
