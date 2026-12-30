package file_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/openova-io/openova/products/vm-migration/internal/reader"
	"github.com/openova-io/openova/products/vm-migration/internal/reader/file"
	"github.com/openova-io/openova/products/vm-migration/internal/reader/nbd"
	"github.com/openova-io/openova/products/vm-migration/internal/reader/nbd/nbdtest"
)

func writeImage(t *testing.T, n int) (string, []byte) {
	t.Helper()
	data := make([]byte, n)
	for i := range data {
		data[i] = byte(i*7 + i/4096)
	}
	p := filepath.Join(t.TempDir(), "disk.img")
	if err := os.WriteFile(p, data, 0o600); err != nil {
		t.Fatal(err)
	}
	return p, data
}

func TestOpenServesTheFile(t *testing.T) {
	prog := nbdtest.NeedTool(t, "nbdkit")
	path, data := writeImage(t, 3<<20+512)
	exp, err := file.Reader{Nbdkit: prog}.Open(context.Background(), reader.OpenRequest{Disk: reader.Disk{Key: 2000, File: path}})
	if err != nil {
		t.Fatal(err)
	}
	if exp.Size() != int64(len(data)) {
		t.Fatalf("Size = %d, want %d", exp.Size(), len(data))
	}
	if !strings.HasPrefix(exp.URI(), "nbd+unix:///?socket=") {
		t.Fatalf("URI = %q", exp.URI())
	}
	a, err := nbd.ParseURI(exp.URI())
	if err != nil {
		t.Fatal(err)
	}
	c, err := nbd.Dial(context.Background(), exp.URI(), 2)
	if err != nil {
		t.Fatal(err)
	}
	got := make([]byte, len(data))
	if n, err := c.ReadAt(got, 0); err != nil || n != len(data) {
		t.Fatalf("ReadAt = %d, %v", n, err)
	}
	if !bytes.Equal(got, data) {
		t.Fatal("the export returned other bytes than the file")
	}
	_ = c.Close()
	if err := exp.Close(); err != nil {
		t.Fatalf("Close = %v", err)
	}
	if _, err := os.Stat(filepath.Dir(a.Addr)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("socket directory after Close: %v, want it removed", err)
	}
	if err := exp.Close(); err != nil {
		t.Fatalf("second Close = %v", err)
	}
	if _, err := nbd.Dial(context.Background(), exp.URI(), 1); err == nil {
		t.Fatal("the export still answers after Close")
	}
}

func TestOpenErrors(t *testing.T) {
	path, _ := writeImage(t, 4096)
	ctx := context.Background()
	if _, err := (file.Reader{}).Open(ctx, reader.OpenRequest{Disk: reader.Disk{Key: 1}}); err == nil || !strings.Contains(err.Error(), "names no file") {
		t.Errorf("Open without a file = %v", err)
	}
	if _, err := (file.Reader{}).Open(ctx, reader.OpenRequest{Disk: reader.Disk{Key: 1, File: path + ".missing"}}); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("Open of a missing file = %v, want not-exist", err)
	}
	if _, err := (file.Reader{}).Open(ctx, reader.OpenRequest{Disk: reader.Disk{Key: 1, File: filepath.Dir(path)}}); err == nil || !strings.Contains(err.Error(), "directory") {
		t.Errorf("Open of a directory = %v", err)
	}
	if _, err := (file.Reader{Nbdkit: filepath.Join(t.TempDir(), "no-nbdkit")}).Open(ctx, reader.OpenRequest{Disk: reader.Disk{Key: 1, File: path}}); err == nil || !strings.Contains(err.Error(), "start") {
		t.Errorf("Open with a missing program = %v", err)
	}
	t.Setenv(fakeEnv, "exit")
	_, err := file.Reader{Nbdkit: self(t)}.Open(ctx, reader.OpenRequest{Disk: reader.Disk{Key: 1, File: path}})
	if err == nil || !strings.Contains(err.Error(), "exited before serving") || !strings.Contains(err.Error(), "cannot open the file") {
		t.Errorf("Open with a program that exits = %v, want the exit and its stderr", err)
	}
}

// fakeEnv makes the test binary act as an nbdkit that never serves: "exit"
// fails at once with a message on stderr, "hang" waits without serving.
const fakeEnv = "VMCOPY_TEST_FAKE_NBDKIT"

func TestMain(m *testing.M) {
	switch os.Getenv(fakeEnv) {
	case "exit":
		fmt.Fprintln(os.Stderr, "fake nbdkit: cannot open the file")
		os.Exit(3)
	case "hang":
		time.Sleep(time.Minute)
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func self(t *testing.T) string {
	t.Helper()
	p, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func TestOpenStopsOnContextAndTimeout(t *testing.T) {
	path, _ := writeImage(t, 4096)
	t.Setenv(fakeEnv, "hang")
	start := time.Now()
	_, err := file.Reader{Nbdkit: self(t), StartTimeout: 300 * time.Millisecond}.Open(context.Background(), reader.OpenRequest{Disk: reader.Disk{Key: 1, File: path}})
	if err == nil || !strings.Contains(err.Error(), "did not serve") {
		t.Fatalf("Open against a program that never serves = %v", err)
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Fatalf("Open took %s to give up and stop the program, want about the start timeout", d)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err = file.Reader{Nbdkit: self(t)}.Open(ctx, reader.OpenRequest{Disk: reader.Disk{Key: 1, File: path}})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Open with a canceled context = %v, want context.Canceled", err)
	}
}

func writeInventory(t *testing.T, body string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "inventory.json")
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestInventory(t *testing.T) {
	img, _ := writeImage(t, 10000)
	empty := filepath.Join(t.TempDir(), "empty.img")
	if err := os.WriteFile(empty, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	body := `{"disks":[
	  {"key":2000,"file":"` + img + `","changeId":"c3","allocated":[{"offset":0,"length":4096}],"changes":{"c2":[{"offset":8192,"length":512}],"c1":[]}},
	  {"key":2001,"file":"` + img + `","changeId":"x"},
	  {"key":2002,"file":"` + empty + `","changeId":"e"}]}`
	inv, err := file.LoadInventory(writeInventory(t, body))
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	for _, tc := range []struct {
		key   int32
		since string
		want  []reader.Area
		now   string
	}{
		{2000, "", []reader.Area{{Offset: 0, Length: 4096}}, "c3"},
		{2000, "c2", []reader.Area{{Offset: 8192, Length: 512}}, "c3"},
		{2000, "c1", []reader.Area{}, "c3"},
		{2001, "", []reader.Area{{Offset: 0, Length: 10000}}, "x"},
		{2002, "", []reader.Area{}, "e"},
	} {
		got, now, err := inv.Areas(ctx, "vm-1", "snap", reader.Disk{Key: tc.key}, tc.since)
		if err != nil || now != tc.now || !reflect.DeepEqual(got, tc.want) {
			t.Errorf("Areas(%d, %q) = %v, %q, %v; want %v, %q", tc.key, tc.since, got, now, err, tc.want, tc.now)
		}
	}
	if _, _, err := inv.Areas(ctx, "vm-1", "snap", reader.Disk{Key: 2000}, "c0"); !errors.Is(err, reader.ErrChangeIDInvalid) {
		t.Errorf("Areas since an unknown identifier = %v, want ErrChangeIDInvalid", err)
	}
	if _, _, err := inv.Areas(ctx, "vm-1", "snap", reader.Disk{Key: 7}, ""); err == nil || errors.Is(err, reader.ErrChangeIDInvalid) {
		t.Errorf("Areas of an unknown disk = %v, want a plain error", err)
	}
	d, err := inv.Disk(2001)
	if err != nil || d != (reader.Disk{Key: 2001, File: img, CapacityBytes: 10000}) {
		t.Errorf("Disk(2001) = %+v, %v", d, err)
	}
	if _, err := inv.Disk(9); err == nil {
		t.Error("Disk of an unknown key returned no error")
	}
	// The areas returned are copies; changing them does not change the inventory.
	got, _, _ := inv.Areas(ctx, "", "", reader.Disk{Key: 2000}, "")
	got[0].Length = 1
	again, _, _ := inv.Areas(ctx, "", "", reader.Disk{Key: 2000}, "")
	if again[0].Length != 4096 {
		t.Errorf("Areas returned the inventory's own slice")
	}
}

func TestLoadInventoryErrors(t *testing.T) {
	for name, c := range map[string][2]string{
		"malformed":     {`{"disks":[`, "unexpected EOF"},
		"unknown field": {`{"disks":[{"key":1,"file":"/x","changeId":"c","size":3}]}`, `unknown field "size"`},
		"no disks":      {`{"disks":[]}`, "lists no disk"},
		"no file":       {`{"disks":[{"key":1,"changeId":"c"}]}`, "disk 1 needs both a file and a changeId"},
		"no changeId":   {`{"disks":[{"key":1,"file":"/x"}]}`, "disk 1 needs both a file and a changeId"},
		"duplicate":     {`{"disks":[{"key":1,"file":"/a","changeId":"c"},{"key":1,"file":"/b","changeId":"c"}]}`, "lists disk 1 twice"},
	} {
		if _, err := file.LoadInventory(writeInventory(t, c[0])); err == nil || !strings.Contains(err.Error(), c[1]) {
			t.Errorf("%s: LoadInventory returned %v, want %q", name, err, c[1])
		}
	}
	if _, err := file.LoadInventory(filepath.Join(t.TempDir(), "absent.json")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("LoadInventory of a missing file = %v", err)
	}
}
