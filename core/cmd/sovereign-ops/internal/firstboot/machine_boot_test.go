package firstboot

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// given makes the fake node a machine its owner gave, prepared.
func given(t *testing.T, b *boot) {
	t.Helper()
	data, err := json.Marshal(&record{NodeIP: "192.0.2.10", Ready: true})
	if err != nil {
		t.Fatal(err)
	}
	put(t, b.root, machineRecord, string(data))
}

// TestTheWholeBootFromTheStandardInput: a document handed over a connection
// gives the same boot as one user data holds, and no file keeps it.
func TestTheWholeBootFromTheStandardInput(t *testing.T) {
	b, _, log, s := documentBoot(t)
	b.doc = nil
	b.docBody = func() ([]byte, error) { return readDocument("-", bytes.NewReader(s.object)) }
	if _, err := runBoot(context.Background(), b, ""); err != nil {
		t.Fatalf("run: %v\n%s", err, log)
	}
	if !exists(b.root, doneDir+"/complete") || s.reads != 0 {
		t.Errorf("not complete, or the object store was asked %d times", s.reads)
	}
	if strings.Contains(log.String(), "SECRET") {
		t.Errorf("a secret in the log:\n%s", log)
	}
}

func TestADocumentOfAFileIsBounded(t *testing.T) {
	file := filepath.Join(t.TempDir(), "document")
	if err := os.WriteFile(file, []byte("text"), 0o600); err != nil {
		t.Fatal(err)
	}
	if body, err := readDocument(file, nil); err != nil || string(body) != "text" {
		t.Errorf("%q, %v", body, err)
	}
	if _, err := readDocument("-", bytes.NewReader(make([]byte, documentLimit+1))); err == nil {
		t.Error("a document without a bound was read")
	}
	if _, err := readDocument(file+"-none", nil); err == nil {
		t.Error("a missing file was read")
	}
}

func TestRunTakesExactlyOneSource(t *testing.T) {
	root := t.TempDir()
	for _, args := range [][]string{
		{"run"},
		{"run", "--want=v1", "--document-file=-"},
		{"run", "--document-file=x", "--document=https://store.example.invalid/x"},
	} {
		if _, err := Main(context.Background(), append(args, "--root="+root), io.Discard); err == nil || err.Error() != usage {
			t.Errorf("%v: %v", args, err)
		}
	}
	if !strings.Contains(usage, strings.TrimPrefix(machineUsage, "usage: firstboot ")) {
		t.Error("the usage does not name the actions of a given machine")
	}
}

// TestEncryptionBetweenNodesIsOffOnlyOnTheMachineThatCannot: the network
// agent runs without it on a given machine whose kernel lacks the module, and
// the kit's release reads the same from the start. Every other node keeps it.
func TestEncryptionBetweenNodesIsOffOnlyOnTheMachineThatCannot(t *testing.T) {
	for name, c := range map[string]struct{ given, missing, off bool }{
		"a machine of a cloud, no module": {false, true, false},
		"a given machine with the module": {true, false, false},
		"a given machine without it":      {true, true, true},
	} {
		t.Run(name, func(t *testing.T) {
			b, f, log := newTestBoot(t, newLogServer(t, 200).URL, nil)
			if c.given {
				given(t, b)
			}
			if c.missing {
				f.fail["modprobe -n -q wireguard"] = -1
			}
			if _, err := runBoot(context.Background(), b, "v1"); err != nil {
				t.Fatalf("%v\n%s", err, log)
			}
			agent, values, flux := false, -1, -1
			for i, x := range f.cmds {
				line := x.Name + " " + strings.Join(x.Args, " ")
				if x.Name == "helm" && strings.Contains(line, "encryption.enabled=false") {
					agent = true
				}
				if string(x.Stdin) == ciliumMachineValues(noneMode) {
					values = i
				}
				if strings.HasSuffix(line, "/flux-bootstrap.yaml") {
					flux = i
				}
			}
			if agent != c.off || (values >= 0) != c.off {
				t.Errorf("agent without encryption %v, kit without encryption %v, want %v", agent, values >= 0, c.off)
			}
			if c.off && values > flux {
				t.Error("Flux knows its source before the value is there")
			}
		})
	}
}

// TestTheOwnersCloudInitLogIsNeverSent: on a given machine the program sends
// its own log, and the owner's cloud-init lines stay on the machine.
func TestTheOwnersCloudInitLogIsNeverSent(t *testing.T) {
	root := t.TempDir()
	var out bytes.Buffer
	if log, done, err := machineLog(root, &out); err != nil || log != io.Writer(&out) || bootLog(root) != filepath.Join(root, nodeLog) {
		t.Fatalf("a machine of a cloud: %v", err)
	} else {
		done()
	}
	put(t, root, machineRecord, "{}")
	log, done, err := machineLog(root, &out)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(log, "a line\n"); err != nil {
		t.Fatal(err)
	}
	done()
	data, err := os.ReadFile(filepath.Clean(bootLog(root)))
	if err != nil || string(data) != "a line\n" || out.String() != "a line\n" || bootLog(root) != filepath.Join(root, machineBootLog) {
		t.Errorf("%q, %q, %v", data, out.String(), err)
	}
	if _, err := os.Stat(filepath.Join(root, nodeLog)); !errors.Is(err, os.ErrNotExist) {
		t.Error("the owner's log was written")
	}
}
