package main

import (
	"archive/tar"
	"bytes"
	"debug/elf"
	"encoding/binary"
	"errors"
	"io"
	"strings"
	"testing"
	"testing/iotest"
)

const ref = "vm-migration-worker:ci"

// The tests build the image as a tar stream and hand it to run through a fake
// exporter, the same way the docker export reaches it. Each rule has a case
// that passes and a case that fails.

// file is one entry of the fake image; dir makes it a folder.
type file struct {
	name string
	body []byte
	dir  bool
}

// fakeExport serves a tar stream and records what run did with it.
type fakeExport struct {
	stream   []byte
	startErr error
	waitErr  error
	closeErr error
	tailErr  error // read after the last byte of stream, in place of io.EOF
	ref      string
	r        *bytes.Reader
	closed   bool
	waited   bool
}

func (f *fakeExport) export(ref string) (io.ReadCloser, func() error, error) {
	f.ref = ref
	if f.startErr != nil {
		return nil, nil, f.startErr
	}
	f.r = bytes.NewReader(f.stream)
	return fakeStream{f}, func() error { f.waited = true; return f.waitErr }, nil
}

type fakeStream struct{ f *fakeExport }

func (s fakeStream) Read(p []byte) (int, error) {
	n, err := s.f.r.Read(p)
	if err == io.EOF && s.f.tailErr != nil {
		return n, s.f.tailErr
	}
	return n, err
}

func (s fakeStream) Close() error { s.f.closed = true; return s.f.closeErr }

// image is the tar stream of the files.
func image(t *testing.T, files ...file) []byte {
	t.Helper()
	var b bytes.Buffer
	tw := tar.NewWriter(&b)
	for _, f := range files {
		h := &tar.Header{Name: f.name, Mode: 0o644, Size: int64(len(f.body)), Typeflag: tar.TypeReg}
		if f.dir {
			h = &tar.Header{Name: f.name, Mode: 0o755, Typeflag: tar.TypeDir}
		}
		if err := tw.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write(f.body); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

// scanOf runs the command on the image of files and checks its exit code and
// that it read the whole export: the stream closed and the export waited for.
func scanOf(t *testing.T, f *fakeExport, want int, wantOut ...string) string {
	t.Helper()
	var out, errw bytes.Buffer
	got := run([]string{"--image", ref}, f.export, &out, &errw)
	if got != want {
		t.Fatalf("exit %d, want %d\nstdout:\n%sstderr:\n%s", got, want, out.String(), errw.String())
	}
	for _, w := range wantOut {
		if !strings.Contains(out.String(), w) {
			t.Errorf("the output does not say %q:\n%s", w, out.String())
		}
	}
	if f.ref != ref {
		t.Errorf("the export read the image %q, want %q", f.ref, ref)
	}
	if f.startErr == nil && (!f.closed || !f.waited) {
		t.Errorf("the export was not closed and waited for (closed %v, waited %v)", f.closed, f.waited)
	}
	return out.String()
}

// padded is prefix, then 70000 zero bytes, then the library's name: a binary
// file over 64 KiB that holds it.
func padded(prefix []byte) []byte {
	b := append([]byte{}, prefix...)
	b = append(b, make([]byte, 70000)...)
	return append(b, needle+".8"...)
}

// bigText names the library and its mount path in 128 KiB of text.
var bigText = []byte(strings.Repeat("mount /opt/vmware-vix-disklib-distrib, load libvixDiskLib.so.8\n", 2000))

func write(t *testing.T, w io.Writer, v any) {
	t.Helper()
	if err := binary.Write(w, binary.LittleEndian, v); err != nil {
		t.Fatal(err)
	}
}

func pad(b *bytes.Buffer, off uint64) {
	for uint64(len(b.Bytes())) < off {
		b.WriteByte(0)
	}
}

func elfHeader() elf.Header64 {
	var ident [elf.EI_NIDENT]byte
	copy(ident[:], elf.ELFMAG)
	ident[elf.EI_CLASS] = byte(elf.ELFCLASS64)
	ident[elf.EI_DATA] = byte(elf.ELFDATA2LSB)
	ident[elf.EI_VERSION] = byte(elf.EV_CURRENT)
	return elf.Header64{Ident: ident, Type: uint16(elf.ET_DYN), Machine: uint16(elf.EM_X86_64),
		Version: uint32(elf.EV_CURRENT), Ehsize: 64, Phentsize: 56, Shentsize: 64}
}

// sharedObject is a small ELF shared object whose own soname is soname: the
// sections .dynstr, .dynamic (one DT_SONAME) and .shstrtab. It is checked to
// read back as that soname, so a case that fails fails by the soname.
func sharedObject(t *testing.T, soname string) []byte {
	t.Helper()
	dynstr := append(append([]byte{0}, soname...), 0)
	shstr := []byte("\x00.dynstr\x00.dynamic\x00.shstrtab\x00")
	var dyn bytes.Buffer
	write(t, &dyn, []elf.Dyn64{{Tag: int64(elf.DT_SONAME), Val: 1}, {Tag: int64(elf.DT_NULL)}})
	dynstrOff := uint64(64)
	dynOff := (dynstrOff + uint64(len(dynstr)) + 7) &^ 7
	dynSize := uint64(len(dyn.Bytes()))
	shstrOff := dynOff + dynSize
	shOff := (shstrOff + uint64(len(shstr)) + 7) &^ 7
	hdr := elfHeader()
	hdr.Shoff, hdr.Shnum, hdr.Shstrndx = shOff, 4, 3
	var b bytes.Buffer
	write(t, &b, hdr)
	b.Write(dynstr)
	pad(&b, dynOff)
	b.Write(dyn.Bytes())
	b.Write(shstr)
	pad(&b, shOff)
	write(t, &b, []elf.Section64{
		{},
		{Name: 1, Type: uint32(elf.SHT_STRTAB), Off: dynstrOff, Size: uint64(len(dynstr)), Addralign: 1},
		{Name: 9, Type: uint32(elf.SHT_DYNAMIC), Off: dynOff, Size: dynSize, Link: 1, Addralign: 8, Entsize: 16},
		{Name: 18, Type: uint32(elf.SHT_STRTAB), Off: shstrOff, Size: uint64(len(shstr)), Addralign: 1},
	})
	f, err := elf.NewFile(bytes.NewReader(b.Bytes()))
	if err != nil {
		t.Fatalf("the fixture is not an ELF: %v", err)
	}
	got, err := f.DynString(elf.DT_SONAME)
	if err != nil || len(got) != 1 || got[0] != soname {
		t.Fatalf("the fixture's soname reads %q, %v; want %q", got, err, soname)
	}
	return b.Bytes()
}

// noSections is an ELF without section headers; dynamic gives it a dynamic
// segment, whose soname the command cannot read.
func noSections(t *testing.T, dynamic bool) []byte {
	t.Helper()
	hdr := elfHeader()
	var b bytes.Buffer
	if !dynamic {
		hdr.Type = uint16(elf.ET_EXEC)
		write(t, &b, hdr)
		return b.Bytes()
	}
	hdr.Phoff, hdr.Phnum = 64, 1
	write(t, &b, hdr)
	write(t, &b, elf.Prog64{Type: uint32(elf.PT_DYNAMIC), Off: 64 + 56, Filesz: 32, Memsz: 32, Align: 8})
	b.Write(make([]byte, 32))
	return b.Bytes()
}

func TestALargeTextFileThatNamesTheLibraryPasses(t *testing.T) {
	scanOf(t, &fakeExport{stream: image(t, file{name: "usr/share/doc/vddk.md", body: bigText})}, 0,
		"vendor disk library: none in the image "+ref)
}

// Image case 1 of the rules: the VDDK plug-in of nbdkit only names the library.
func TestAnELFPlugInThatOnlyNamesTheLibraryPasses(t *testing.T) {
	plugin := padded(sharedObject(t, "nbdkit-vddk-plugin.so"))
	scanOf(t, &fakeExport{stream: image(t, file{name: "usr/lib/nbdkit/plugins/nbdkit-vddk-plugin.so", body: plugin})}, 0,
		"vendor disk library: none in the image "+ref)
}

// Image case 2: the library under another name keeps its soname.
func TestTheLibraryUnderAnotherNameFailsByItsSoname(t *testing.T) {
	library := padded(sharedObject(t, "libvixDiskLib.so.8"))
	scanOf(t, &fakeExport{stream: image(t, file{name: "usr/lib/blob.so", body: library})}, 1,
		"FOUND usr/lib/blob.so: a binary file over 64 KiB",
		"vendor disk library: found in the image "+ref+"; it may live only in a private registry")
}

// Image case 3: a path that names the library, its archive or its folder.
func TestALibraryFileNameFails(t *testing.T) {
	for _, c := range []file{
		{name: "opt/lib/libvixDiskLib.so.8", body: []byte("x\n")},
		{name: "./vendor/VMware-vix-disklib-8.0.3.tar.gz", body: []byte("x\n")},
		{name: "opt/vmware-vix-disklib-distrib/", dir: true},
	} {
		t.Run(c.name, func(t *testing.T) {
			name := strings.TrimSuffix(strings.TrimPrefix(c.name, "./"), "/")
			scanOf(t, &fakeExport{stream: image(t, c)}, 1, "FOUND "+name+": the path names the vendor disk library")
		})
	}
}

// Image case 4: a large binary that is not an ELF and holds the library's name.
func TestARenamedLargeBinaryThatIsNotAnELFFails(t *testing.T) {
	scanOf(t, &fakeExport{stream: image(t, file{name: "tools/blob.bin", body: padded(nil)})}, 1,
		"FOUND tools/blob.bin: a binary file over 64 KiB")
}

func TestABinaryOf64KiBOrLessPasses(t *testing.T) {
	body := padded(nil)
	body = body[len(body)-limit:]
	scanOf(t, &fakeExport{stream: image(t, file{name: "tools/small.bin", body: body})}, 0)
}

func TestAnELFWithADynamicSegmentAndNoSectionsFails(t *testing.T) {
	scanOf(t, &fakeExport{stream: image(t, file{name: "usr/lib/stripped.so", body: padded(noSections(t, true))})}, 1,
		"FOUND usr/lib/stripped.so: a binary file over 64 KiB")
}

func TestAStaticELFThatNamesTheLibraryPasses(t *testing.T) {
	scanOf(t, &fakeExport{stream: image(t, file{name: "usr/bin/virt-v2v-helper", body: padded(noSections(t, false))})}, 0)
}

func TestTheNameIsFoundAcrossEveryReadBoundary(t *testing.T) {
	data := append(make([]byte, 40000), needle...)
	nul, hit, err := inspect(iotest.OneByteReader(bytes.NewReader(data)))
	if err != nil || !nul || !hit {
		t.Fatalf("one byte at a time: binary %v, hit %v, err %v; want true, true, nil", nul, hit, err)
	}
	if _, hit, _ := inspect(bytes.NewReader(data[:len(data)-1])); hit {
		t.Fatalf("a cut name was found")
	}
}

// A failed export is a failure, never a pass, even when what was read is clean.
func TestAFailedExportIsNotAPass(t *testing.T) {
	clean := image(t, file{name: "usr/share/doc/vddk.md", body: bigText}, file{name: "tools/blob.bin", body: padded([]byte("x"))[:limit]})
	for _, c := range []struct {
		name string
		f    *fakeExport
		says string
	}{
		{"the container cannot be created", &fakeExport{startErr: errors.New("docker create: no such image")}, "no such image"},
		{"the export exits with an error after a clean stream", &fakeExport{stream: clean, waitErr: errors.New("docker export: exit status 1")}, "exit status 1"},
		{"the container cannot be removed", &fakeExport{stream: clean, waitErr: errors.New("docker rm: exit status 1")}, "docker rm"},
		{"the stream ends inside a file", &fakeExport{stream: clean[:len(clean)/2]}, "unexpected EOF"},
		{"the stream is not a tar archive", &fakeExport{stream: bytes.Repeat([]byte("not a tar "), 200)}, "tar stream"},
		{"the stream breaks after the end of the archive", &fakeExport{stream: clean, tailErr: errors.New("read |0: connection reset by peer")}, "connection reset by peer"},
		{"the stream cannot be closed", &fakeExport{stream: clean, closeErr: errors.New("close |0: file already closed")}, "file already closed"},
	} {
		t.Run(c.name, func(t *testing.T) {
			out := scanOf(t, c.f, 2, "FAIL the files of "+ref+" could not be read: ", c.says)
			if strings.Contains(out, "none in the image") {
				t.Errorf("a failed export reads as a pass:\n%s", out)
			}
		})
	}
}

func TestWrongUsageIsExit2(t *testing.T) {
	for _, args := range [][]string{nil, {"--image"}, {"--image", ""}, {"--image", ref, "more"}, {"--repo"}} {
		f := &fakeExport{stream: image(t)}
		var out, errw bytes.Buffer
		if got := run(args, f.export, &out, &errw); got != 2 || f.ref != "" {
			t.Errorf("%q: exit %d, image read %q; want exit 2 and no image read", args, got, f.ref)
		}
	}
}
