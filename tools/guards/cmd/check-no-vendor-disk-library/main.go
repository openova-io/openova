// Command check-no-vendor-disk-library holds that no file of the vendor's disk
// library (VDDK) is in a container image built from this repository.
//
// The migration read path uses the vendor's disk library. It may be held only in
// the private project of a Sovereign's own registry, never in an image this open
// repository publishes. The rule is absolute: there is no allow-list.
// scripts/check-no-vendor-disk-library.sh --repo holds the same for the tracked
// files of the checkout; this command reads every file of an image.
//
// It exports the file system of the image (docker create, docker export, docker
// rm) and reads the tar stream. Four rules, over every path of the image:
//
//	name     a path that matches, in any case, vixdisklib, vix-disklib or
//	         vmware-vix fails: the vendor archive and its unpacked folder under
//	         their own names
//	binary   a binary file (one that holds a NUL byte) larger than 64 KiB that
//	         holds the bytes libvixDiskLib.so fails: the library under another
//	         name
//	text     a file without a NUL byte only names the library or its mount
//	         path and passes, whatever its size
//	soname   an ELF program or plug-in whose own soname is not the library's
//	         only names the library it loads (the VDDK plug-in of nbdkit,
//	         virt-v2v) and passes; the library keeps its soname under any file
//	         name. An ELF with a dynamic segment whose soname cannot be read
//	         fails.
//
// A failed export is a failure, never a pass: a container that cannot be
// created, an export that ends early or exits with an error, a tar stream that
// cannot be read, or a container that cannot be removed is exit 2.
//
// Known limits: a symbolic or hard link is read by its path only (its target is
// read where it is stored). A file inside an archive inside the image is not
// unpacked.
//
// Usage, from tools/guards:
//
//	go run ./cmd/check-no-vendor-disk-library --image <ref>
//
// Exit codes: 0 nothing found; 1 a finding (one line per path); 2 wrong usage,
// or the files of the image could not be read.
package main

import (
	"archive/tar"
	"bytes"
	"debug/elf"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"regexp"
	"strings"
)

const (
	needle = "libvixDiskLib.so"
	limit  = 64 << 10
)

var (
	reName   = regexp.MustCompile(`(?i)vixdisklib|vix-disklib|vmware-vix`)
	reSoname = regexp.MustCompile(`(?i)^libvixdisklib`)
	elfMagic = []byte(elf.ELFMAG)
)

// exporter gives the file system of the image ref as a tar stream. The caller
// reads the stream to its end, closes it, then calls wait, which returns the
// error of the export: an export that exited with an error, or a container
// that could not be removed.
type exporter func(ref string) (stream io.ReadCloser, wait func() error, err error)

func main() { os.Exit(run(os.Args[1:], docker, os.Stdout, os.Stderr)) }

func run(args []string, export exporter, out, errw io.Writer) int {
	flags := flag.NewFlagSet("check-no-vendor-disk-library", flag.ContinueOnError)
	flags.SetOutput(errw)
	ref := flags.String("image", "", "the local image whose files are read")
	if err := flags.Parse(args); err != nil {
		return 2
	}
	if *ref == "" || flags.NArg() != 0 {
		say(errw, "usage: go run ./cmd/check-no-vendor-disk-library --image <ref>\n")
		return 2
	}
	found, err := scanImage(*ref, export, out)
	switch {
	case err != nil:
		say(out, "FAIL the files of %s could not be read: %v\n", *ref, err)
		return 2
	case found > 0:
		say(out, "vendor disk library: found in the image %s; it may live only in a private registry\n", *ref)
		return 1
	}
	say(out, "vendor disk library: none in the image %s\n", *ref)
	return 0
}

// scanImage exports ref and scans every file of it. Any error of the export,
// of the stream or of the removal is returned: the scan is then not complete.
func scanImage(ref string, export exporter, out io.Writer) (int, error) {
	stream, wait, err := export(ref)
	if err != nil {
		return 0, err
	}
	found, err := scan(stream, out)
	if err == nil {
		// The export runs to its end: what follows the end of the archive is read too.
		_, err = io.Copy(io.Discard, stream)
	}
	return found, errors.Join(err, stream.Close(), wait())
}

// scan reads a tar stream and prints one line per finding. It returns the
// number of findings, or an error when the stream cannot be read to the end
// of its archive.
func scan(r io.Reader, out io.Writer) (int, error) {
	tr := tar.NewReader(r)
	found := 0
	for {
		h, err := tr.Next()
		if err == io.EOF {
			return found, nil
		}
		if err != nil {
			return found, fmt.Errorf("tar stream: %w", err)
		}
		name := strings.TrimPrefix(path.Clean("/"+h.Name), "/")
		if reName.MatchString(name) {
			say(out, "FOUND %s: the path names the vendor disk library\n", name)
			found++
		}
		if !h.FileInfo().Mode().IsRegular() || h.Size <= limit {
			continue
		}
		library, err := holdsLibrary(tr)
		if err != nil {
			return found, fmt.Errorf("%s: %w", name, err)
		}
		if library {
			say(out, "FOUND %s: a binary file over 64 KiB that holds %s and is not an ELF that only names it\n", name, needle)
			found++
		}
	}
}

// holdsLibrary reads one file of more than 64 KiB: it is the library when it is
// binary, holds the needle, and is not an ELF whose own soname is another.
func holdsLibrary(r io.Reader) (bool, error) {
	head := make([]byte, len(elfMagic))
	n, err := io.ReadFull(r, head)
	if err != nil && !errors.Is(err, io.ErrUnexpectedEOF) {
		return false, err
	}
	head = head[:n]
	if !bytes.Equal(head, elfMagic) {
		binary, hit, err := inspect(io.MultiReader(bytes.NewReader(head), r))
		return binary && hit, err
	}
	body, err := io.ReadAll(io.MultiReader(bytes.NewReader(head), r))
	if err != nil {
		return false, err
	}
	binary, hit, _ := inspect(bytes.NewReader(body))
	return binary && hit && !namesOnly(body), nil
}

// inspect reads r to its end and says whether it holds a NUL byte and the needle.
func inspect(r io.Reader) (binary, hit bool, err error) {
	keep := len(needle) - 1
	win := make([]byte, keep+32<<10)
	held := 0
	for {
		n, rerr := r.Read(win[held:])
		if n > 0 {
			binary = binary || bytes.IndexByte(win[held:held+n], 0) >= 0
			data := win[:held+n]
			hit = hit || bytes.Contains(data, []byte(needle))
			held = copy(win, data[max(0, len(data)-keep):])
		}
		if rerr == io.EOF {
			return binary, hit, nil
		}
		if rerr != nil {
			return binary, hit, rerr
		}
	}
}

// namesOnly says whether body is an ELF object whose own soname, if it has one,
// is not the library's.
func namesOnly(body []byte) bool {
	f, err := elf.NewFile(bytes.NewReader(body))
	if err != nil {
		return false
	}
	if f.SectionByType(elf.SHT_DYNAMIC) == nil {
		for _, p := range f.Progs {
			if p.Type == elf.PT_DYNAMIC {
				return false // dynamic, but its soname cannot be read
			}
		}
		return true
	}
	sonames, err := f.DynString(elf.DT_SONAME)
	if err != nil {
		return false
	}
	for _, s := range sonames {
		if reSoname.MatchString(s) {
			return false
		}
	}
	return true
}

// docker exports the file system of a local image through a container it
// creates and removes.
func docker(ref string) (io.ReadCloser, func() error, error) {
	created, err := exec.Command("docker", "create", ref).Output() // #nosec G204 -- the image reference of the workflow step is an argument, never a shell
	if err != nil {
		return nil, nil, fmt.Errorf("docker create %s: %w", ref, err)
	}
	id := strings.TrimSpace(string(created))
	remove := func() error {
		out, err := exec.Command("docker", "rm", "-f", "-v", id).CombinedOutput() // #nosec G204 -- the id docker create printed
		if err != nil {
			return fmt.Errorf("docker rm %s: %w: %s", id, err, strings.TrimSpace(string(out)))
		}
		return nil
	}
	cmd := exec.Command("docker", "export", id) // #nosec G204 -- the id docker create printed
	cmd.Stderr = os.Stderr
	stream, err := cmd.StdoutPipe()
	if err == nil {
		err = cmd.Start()
	}
	if err != nil {
		return nil, nil, errors.Join(fmt.Errorf("docker export %s: %w", id, err), remove())
	}
	wait := func() error {
		var exported error
		if err := cmd.Wait(); err != nil {
			exported = fmt.Errorf("docker export %s: %w", id, err)
		}
		return errors.Join(exported, remove())
	}
	return stream, wait, nil
}

func say(w io.Writer, format string, args ...any) {
	_, _ = fmt.Fprintf(w, format, args...)
}
