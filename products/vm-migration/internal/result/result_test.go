package result_test

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/openova-io/openova/products/vm-migration/internal/result"
)

func TestWriteTheDocument(t *testing.T) {
	cycle := 3
	removed := true
	path := filepath.Join(t.TempDir(), "termination-log")
	err := result.Write(path, result.Result{
		Command:         "sync",
		VM:              "vm-42",
		Cycle:           &cycle,
		OK:              true,
		SnapshotRemoved: &removed,
		Seconds:         1.5,
		Disks: []result.Disk{
			{Key: 2000, ChangeID: "52 3a/7", BytesCopied: 4096, Areas: 2},
			{Key: 2001, ChangeID: "52 3a/8", BytesCopied: 10, FullResync: true},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(filepath.Clean(path))
	if err != nil {
		t.Fatal(err)
	}
	want := `{"schema":"openova.io/vmcopy-result/v1","command":"sync","vm":"vm-42","cycle":3,"ok":true,` +
		`"snapshotRemoved":true,"seconds":1.5,"disks":[` +
		`{"key":2000,"changeId":"52 3a/7","bytesCopied":4096,"areas":2,"fullResync":false},` +
		`{"key":2001,"changeId":"52 3a/8","bytesCopied":10,"fullResync":true}]}`
	if string(got) != want {
		t.Fatalf("document\n got %s\nwant %s", got, want)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("mode %v, want 0600", info.Mode().Perm())
	}
}

func TestAFailureWithoutDisks(t *testing.T) {
	b, err := result.Encode(result.Result{
		Command: "fetch",
		Error:   &result.Error{Reason: result.ChecksumMismatch, Message: "the sha256 differs"},
	})
	if err != nil {
		t.Fatal(err)
	}
	want := `{"schema":"openova.io/vmcopy-result/v1","command":"fetch","ok":false,"seconds":0,"disks":[],` +
		`"error":{"reason":"ChecksumMismatch","message":"the sha256 differs"}}`
	if string(b) != want {
		t.Fatalf("document\n got %s\nwant %s", b, want)
	}
}

func TestTheSchemaIsAlwaysSet(t *testing.T) {
	b, err := result.Encode(result.Result{Schema: "something else", Command: "convert"})
	if err != nil {
		t.Fatal(err)
	}
	var r result.Result
	if err := json.Unmarshal(b, &r); err != nil {
		t.Fatal(err)
	}
	if r.Schema != result.Schema {
		t.Fatalf("schema %q", r.Schema)
	}
}

func TestDataIsKept(t *testing.T) {
	b, err := result.Encode(result.Result{Command: "convert", OK: true, Data: json.RawMessage(`{"os":"linux"}`)})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), `"data":{"os":"linux"}`) {
		t.Fatalf("document %s", b)
	}
}

func TestFailCutsTheMessage(t *testing.T) {
	long := strings.Repeat("é", 600)
	e := result.Fail(result.ReadFailed, long)
	if e.Reason != result.ReadFailed {
		t.Fatalf("reason %q", e.Reason)
	}
	if n := utf8.RuneCountInString(e.Message); n != result.MaxMessage {
		t.Fatalf("%d runes, want %d", n, result.MaxMessage)
	}
	if !strings.HasSuffix(e.Message, "…") || !strings.HasPrefix(e.Message, "éé") {
		t.Fatalf("message %q", e.Message)
	}

	short := result.Fail(result.Timeout, "too slow")
	if short.Message != "too slow" {
		t.Fatalf("message %q", short.Message)
	}
	exact := strings.Repeat("a", result.MaxMessage)
	if got := result.Fail(result.Timeout, exact).Message; got != exact {
		t.Fatalf("a message of exactly %d runes changed to %q", result.MaxMessage, got)
	}

	bad := result.Fail(result.ReadFailed, "a\xffb")
	if !utf8.ValidString(bad.Message) || bad.Message != "a�b" {
		t.Fatalf("message %q", bad.Message)
	}
}

func TestEncodeCutsTheMessage(t *testing.T) {
	b, err := result.Encode(result.Result{
		Command: "sync",
		Error:   &result.Error{Reason: result.WriteFailed, Message: strings.Repeat("x", 2000)},
	})
	if err != nil {
		t.Fatal(err)
	}
	var r result.Result
	if err := json.Unmarshal(b, &r); err != nil {
		t.Fatal(err)
	}
	if r.Error == nil || utf8.RuneCountInString(r.Error.Message) != result.MaxMessage {
		t.Fatalf("error %+v", r.Error)
	}
}

func disks(n int32) []result.Disk {
	var d []result.Disk
	for i := int32(0); i < n; i++ {
		d = append(d, result.Disk{Key: 2000 + i, ChangeID: "52 3a 5f 0c 11 9e 4b 7a/1234", BytesCopied: 1 << 40, Areas: 123456})
	}
	return d
}

func TestTheAreasGoWhenTheDocumentIsTooLong(t *testing.T) {
	// 38 disks with their areas are longer than 4096 bytes, without
	// them they fit.
	r := result.Result{Command: "sync", OK: true, Disks: disks(38)}
	withAreas, err := json.Marshal(r)
	if err != nil {
		t.Fatal(err)
	}
	if len(withAreas) <= result.MaxBytes {
		t.Fatalf("the test needs a document over %d bytes, it is %d", result.MaxBytes, len(withAreas))
	}
	b, err := result.Encode(r)
	if err != nil {
		t.Fatal(err)
	}
	if len(b) > result.MaxBytes {
		t.Fatalf("%d bytes", len(b))
	}
	var got result.Result
	if err := json.Unmarshal(b, &got); err != nil {
		t.Fatal(err)
	}
	if len(got.Disks) != 38 {
		t.Fatalf("%d disks", len(got.Disks))
	}
	for _, d := range got.Disks {
		if d.Areas != 0 || d.BytesCopied != 1<<40 || d.ChangeID == "" {
			t.Fatalf("disk %+v", d)
		}
	}
	if r.Disks[0].Areas != 123456 {
		t.Fatal("Encode changed the disks of its caller")
	}

	// A short document keeps its areas.
	b, err = result.Encode(result.Result{Command: "sync", Disks: disks(2)})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Count(string(b), `"areas":123456`) != 2 {
		t.Fatalf("document %s", b)
	}
}

func TestADocumentThatCannotFitIsAnError(t *testing.T) {
	path := filepath.Join(t.TempDir(), "termination-log")
	err := result.Write(path, result.Result{Command: "sync", Disks: disks(100)})
	if err == nil || !strings.Contains(err.Error(), "more than the 4096") {
		t.Fatalf("error %v", err)
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a file was written: %v", err)
	}
}

func TestWriteErrors(t *testing.T) {
	if err := result.Write("", result.Result{Command: "sync"}); err == nil {
		t.Fatal("no error for an empty path")
	}
	path := filepath.Join(t.TempDir(), "missing", "termination-log")
	if err := result.Write(path, result.Result{Command: "sync"}); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("error %v", err)
	}
	bad := result.Result{Command: "convert", Data: json.RawMessage(`{not json`)}
	if _, err := result.Encode(bad); err == nil {
		t.Fatal("no error for data that is not JSON")
	}
}
