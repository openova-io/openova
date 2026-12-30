package secretfile

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// useDir points Dir at a fresh directory for one test.
func useDir(t *testing.T) string {
	t.Helper()
	d := t.TempDir()
	old := Dir
	Dir = d
	t.Cleanup(func() { Dir = old })
	return d
}

func write(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

// The chart mounts the Secret catalyst-pin-broker here; main.go reads the
// key client-secret from it.
func TestDefaultDirIsThePinBrokerMount(t *testing.T) {
	if Dir != "/var/run/secrets/pin-broker" {
		t.Fatalf("Dir = %q, want /var/run/secrets/pin-broker (the chart's mountPath)", Dir)
	}
}

func TestMissingFileIsNotMounted(t *testing.T) {
	d := useDir(t)
	v, err := Read("client-secret")
	if !errors.Is(err, ErrNotMounted) {
		t.Fatalf("Read of a missing file: error %v, want ErrNotMounted", err)
	}
	if want := filepath.Join(d, "client-secret"); !strings.Contains(err.Error(), want) {
		t.Fatalf("error %q does not name the path %s", err, want)
	}
	if v != "" {
		t.Fatalf("Read of a missing file returned %q, want nothing", v)
	}
}

func TestEmptyFileIsRefused(t *testing.T) {
	d := useDir(t)
	for _, content := range []string{"", "\n", "\r\n\n"} {
		write(t, filepath.Join(d, "v"), content)
		v, err := Read("v")
		if !errors.Is(err, ErrEmpty) {
			t.Fatalf("Read of a file holding %q: error %v, want ErrEmpty", content, err)
		}
		if v != "" {
			t.Fatalf("Read of a file holding %q returned %q, want nothing", content, v)
		}
	}
}

func TestTrailingNewlineIsDropped(t *testing.T) {
	d := useDir(t)
	cases := map[string]string{
		"s3cr3t":       "s3cr3t",
		"s3cr3t\n":     "s3cr3t",
		"s3cr3t\r\n":   "s3cr3t",
		"s3cr3t\n\n":   "s3cr3t",
		"line1\nline2": "line1\nline2",
		" padded \n":   " padded ",
	}
	for content, want := range cases {
		write(t, filepath.Join(d, "v"), content)
		got, err := Read("v")
		if err != nil {
			t.Fatalf("Read of a file holding %q: %v", content, err)
		}
		if got != want {
			t.Fatalf("Read of a file holding %q = %q, want %q", content, got, want)
		}
	}
}

// The kubelet writes a Secret volume with its atomic writer: the file is a link
// into ..data, and a rotation swaps ..data to a new directory in one rename.
func TestRotatedFileIsReadAgain(t *testing.T) {
	d := useDir(t)
	publish := func(gen, value string) {
		t.Helper()
		dir := filepath.Join(d, gen)
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		write(t, filepath.Join(dir, "v"), value)
		tmp := filepath.Join(d, "..data_tmp")
		if err := os.Symlink(gen, tmp); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(tmp, filepath.Join(d, "..data")); err != nil {
			t.Fatal(err)
		}
	}
	publish("..2026_12_16_01", "first-value")
	if err := os.Symlink(filepath.Join("..data", "v"), filepath.Join(d, "v")); err != nil {
		t.Fatal(err)
	}
	if got, err := Read("v"); err != nil || got != "first-value" {
		t.Fatalf("Read before the rotation = %q, %v; want first-value", got, err)
	}
	publish("..2026_12_16_02", "second-value\n")
	if got, err := Read("v"); err != nil || got != "second-value" {
		t.Fatalf("Read after the rotation = %q, %v; want second-value", got, err)
	}
}

func TestNameMustBeOneFileName(t *testing.T) {
	d := useDir(t)
	write(t, filepath.Join(d, "v"), "value")
	for _, name := range []string{"", "../v", "sub/v", ".", "..", "..data"} {
		if got, err := Read(name); err == nil {
			t.Fatalf("Read(%q) = %q, want a refusal", name, got)
		} else if errors.Is(err, ErrNotMounted) || errors.Is(err, ErrEmpty) {
			t.Fatalf("Read(%q): %v, want the name refused before any file is read", name, err)
		}
	}
}

// The chart mounts the store's reader Secret catalyst-api-server here.
func TestServerDirIsTheChartMount(t *testing.T) {
	if ServerDir != "/var/run/secrets/catalyst-api-server" {
		t.Fatalf("ServerDir = %q, want /var/run/secrets/catalyst-api-server (the chart's mountPath)", ServerDir)
	}
}

// ReadFrom reads the directory it is given, not Dir.
func TestReadFromReadsItsOwnDirectory(t *testing.T) {
	useDir(t)
	other := t.TempDir()
	write(t, filepath.Join(other, "smtp-user"), "relay-user\n")
	if got, err := ReadFrom(other, "smtp-user"); err != nil || got != "relay-user" {
		t.Fatalf("ReadFrom(other) = %q, %v; want relay-user", got, err)
	}
	if _, err := Read("smtp-user"); !errors.Is(err, ErrNotMounted) {
		t.Fatalf("Read from Dir: %v, want ErrNotMounted (the file is only in the other directory)", err)
	}
	if _, err := ReadFrom(other, "../smtp-user"); err == nil || errors.Is(err, ErrNotMounted) {
		t.Fatalf("ReadFrom with a path name: %v, want the name refused", err)
	}
}

// The handlers build their Keycloak client only when the server client secret
// is mounted, and otherwise say why: ServerClientSecret returns the read error
// (not mounted, empty, unreadable), never an empty value without one.
func TestServerClientSecretReadsTheMount(t *testing.T) {
	d := t.TempDir()
	old := ServerDir
	ServerDir = d
	t.Cleanup(func() { ServerDir = old })
	path := filepath.Join(d, "client-secret")
	if v, err := ServerClientSecret(); !errors.Is(err, ErrNotMounted) || v != "" || !strings.Contains(err.Error(), path) {
		t.Fatalf("not mounted: ServerClientSecret = %q, %v; want \"\" and ErrNotMounted naming %s", v, err, path)
	}
	write(t, path, "\n")
	if v, err := ServerClientSecret(); !errors.Is(err, ErrEmpty) || v != "" || !strings.Contains(err.Error(), path) {
		t.Fatalf("empty: ServerClientSecret = %q, %v; want \"\" and ErrEmpty naming %s", v, err, path)
	}
	write(t, path, "sa-s3cr3t\n")
	if v, err := ServerClientSecret(); err != nil || v != "sa-s3cr3t" {
		t.Fatalf("mounted: ServerClientSecret = %q, %v; want sa-s3cr3t", v, err)
	}
	unreadable := t.TempDir()
	if err := os.Mkdir(filepath.Join(unreadable, "client-secret"), 0o700); err != nil {
		t.Fatal(err)
	}
	ServerDir = unreadable
	path = filepath.Join(unreadable, "client-secret")
	if v, err := ServerClientSecret(); err == nil || v != "" || errors.Is(err, ErrNotMounted) || errors.Is(err, ErrEmpty) || !strings.Contains(err.Error(), path) {
		t.Fatalf("unreadable (a directory): ServerClientSecret = %q, %v; want \"\" and the read error naming %s", v, err, path)
	}
}

// main.go wires the catalyst-pin provider only when the value is not empty: an
// unmounted value must give "" and one warning, a mounted one its value and none.
func TestReadOrWarnGivesNothingAndWarnsWhenNotMounted(t *testing.T) {
	d := useDir(t)
	var warned []string
	warn := func(msg string, _ ...any) { warned = append(warned, msg) }
	if v := ReadOrWarn("client-secret", warn); v != "" || len(warned) != 1 {
		t.Fatalf("not mounted: ReadOrWarn = %q with %d warnings, want \"\" and 1", v, len(warned))
	}
	write(t, filepath.Join(d, "client-secret"), "s3cr3t\n")
	if v := ReadOrWarn("client-secret", warn); v != "s3cr3t" || len(warned) != 1 {
		t.Fatalf("mounted: ReadOrWarn = %q with %d warnings, want s3cr3t and no new one", v, len(warned))
	}
}
