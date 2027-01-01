package main

// ownci flight: the local flight store. A release flight keeps here, on the machine, the small
// facts a later run (the gate dispatch) needs from it: the deployment id, where the two regions'
// kubeconfigs are, and the flight's fire body and sealed variables (sovereign-lifecycle.sh store
// and stored). It lives in RAM, under /dev/shm/ownci-train/ (the folder the design gives the
// flight's files), and is removed by "ownci flight end" when the last run is done.
//
//	ownci flight begin -run <id>                            make the store of one run
//	ownci flight put -run <id> -name <fact> -from <file|->  keep a fact (a copy of the file, or stdin)
//	ownci flight get -run <id> -name <fact> -to <file>      copy a fact to a file (mode 0600); exit 3: absent
//	ownci flight end                                        overwrite every fact with zeros, remove the store
//	ownci flight expire                                     shred the logins nobody used for 72 hours (loginLife)
//
// The store belongs to ONE run: begin records the run's id and the time it began the store (in
// .run, never a secret), put keeps facts only in a store its run began, and get takes facts only
// from a store begun by the run it was told to follow. begin refuses a store that is already
// there: a run that did not finish left it, and it is evidence of a flight that did not finish, so
// it is neither reused nor removed; the message names the store, the run that began it and the one
// command that removes it (end), for a person who reads it first.
//
// The store is a folder only its owner can enter (0700), in a folder of its owner that no one else
// can write, each fact a file only its owner can read (0400). Anything else is refused, as is a
// fact name that is not letters, digits, '.', '_' and '-' (not starting with '.'). Nothing in the
// store is ever printed: get writes only to the file it is given, and every message names the
// store, the run and the fact, never a value. -store moves the store (an absolute path; the
// self-tests).

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"time"
)

const (
	defaultFlightStore = "/dev/shm/ownci-train/flight"
	// maxFact bounds one fact: the store is RAM, and a fact is small (an id, a path, a document).
	maxFact = 1 << 20
	// flightAbsent is get's exit when the fact (or the whole store) is not there.
	flightAbsent = 3
	// runRecord holds the run that began the store; a fact name cannot start with '.'.
	runRecord = ".run"
	maxRunID  = 128
	// loginLife is how long a login of a flight, or the gate's mailbox file, may lie in memory. The
	// flight sets the files' time when it hands over; the pause (14 hours), the longest part one and
	// the longest part two after it are 38 hours, so a judgment that is dispatched is never cut.
	loginLife = 72 * time.Hour
)

// loginsBeside are the files beside the store that let somebody in: the three a person lays down,
// and what a flight, part two of the gate or a run of the standing installation writes for one run
// and shreds itself unless it is killed. The folder standing is not among them: its three files last
// as long as the following (docs/RUNBOOKS.md 0.10).
var loginsBeside = []string{"mothership-key", "parent-kubeconfig", "owner-mailbox", "run", "part-two", standingRunLogins}

// loginsInStore are the facts of the store that let somebody in. Its other facts hold no key.
var loginsInStore = []string{"kubeconfig-a", "kubeconfig-b"}

var flightNameRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)

var errStoreRefused = errors.New("refused")

// ownedDir tells whether fi is a folder of this uid with none of the deny bits.
func ownedDir(fi fs.FileInfo, deny fs.FileMode) bool {
	st, ok := fi.Sys().(*syscall.Stat_t)
	return fi.IsDir() && ok && int64(st.Uid) == int64(os.Geteuid()) && fi.Mode().Perm()&deny == 0
}

// checkParent refuses a store whose folder someone else owns or can write: they could put
// another folder in the store's place.
func checkParent(dir string) error {
	fi, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if !ownedDir(fi, 0o022) {
		return fmt.Errorf("%w: %s, the folder of the store, is not a folder of uid %d that only it can write (mode %v)", errStoreRefused, dir, os.Geteuid(), fi.Mode())
	}
	return nil
}

// openStore checks the store folder and its folder, and opens the store as a root that no name
// can leave; the root must be the folder that was checked.
func openStore(store string) (*os.Root, error) {
	if err := checkParent(filepath.Dir(store)); err != nil {
		return nil, err
	}
	fi, err := os.Lstat(store)
	if err != nil {
		return nil, err
	}
	if !ownedDir(fi, 0o077) {
		return nil, fmt.Errorf("%w: %s is not a folder that only uid %d can enter (mode %v)", errStoreRefused, store, os.Geteuid(), fi.Mode())
	}
	r, err := os.OpenRoot(store)
	if err != nil {
		return nil, err
	}
	if ri, err := r.Stat("."); err != nil || !os.SameFile(fi, ri) {
		_ = r.Close()
		return nil, fmt.Errorf("%w: %s changed while it was opened", errStoreRefused, store)
	}
	return r, nil
}

// readRecord reads which run began the store, and when.
func readRecord(r *os.Root) (run, begun string, err error) {
	f, err := r.Open(runRecord)
	if err != nil {
		return "", "", err
	}
	defer func() { _ = f.Close() }()
	if fi, err := f.Stat(); err != nil || !fi.Mode().IsRegular() {
		return "", "", fmt.Errorf("%s is not a file", runRecord)
	}
	b, err := io.ReadAll(io.LimitReader(f, 512))
	if err != nil {
		return "", "", err
	}
	l := strings.Split(strings.TrimSuffix(string(b), "\n"), "\n")
	if len(l) == 2 {
		run, ok1 := strings.CutPrefix(l[0], "run ")
		begun, ok2 := strings.CutPrefix(l[1], "begun ")
		if ok1 && ok2 && flightNameRE.MatchString(run) {
			return run, begun, nil
		}
	}
	return "", "", fmt.Errorf("%s is not a run record", runRecord)
}

// belongs refuses a store that run did not begin; the error says which run did.
func belongs(r *os.Root, store, run string) error {
	got, begun, err := readRecord(r)
	if err != nil {
		return fmt.Errorf("the flight store %s does not say which run began it (%v)", store, err)
	}
	if got != run {
		return fmt.Errorf("the flight store %s was begun by run %s at %s, not by run %s", store, got, begun, run)
	}
	return nil
}

// staleStore is begin's refusal of a store that is already there.
func staleStore(store string) string {
	who := "begun by a run it does not name"
	if r, err := openStore(store); err == nil {
		if run, begun, err := readRecord(r); err == nil {
			who = fmt.Sprintf("begun by run %s at %s", run, begun)
		}
		_ = r.Close()
	}
	return fmt.Sprintf("a flight store is already at %s, %s: a run that did not finish left it, and a flight never resumes or retries on its own; read it, then remove it with: ownci flight end -store %s", store, who, store)
}

// tmpName is where put writes a fact before it renames it into place; a fact name cannot start
// with '.', so it never meets a fact.
func tmpName(name string) string { return "." + name + ".tmp" }

// storeEntryOK tells whether end may remove an entry: a fact, the run record, or a fact put left
// half-written.
func storeEntryOK(n string) bool {
	if n == runRecord {
		return true
	}
	if t, ok := strings.CutPrefix(n, "."); ok {
		f, ok := strings.CutSuffix(t, ".tmp")
		return ok && flightNameRE.MatchString(f)
	}
	return flightNameRE.MatchString(n)
}

func runFlight(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	refuse := func(code int, format string, a ...any) int {
		_, _ = fmt.Fprintf(stderr, "ownci flight: "+format+"\n", a...)
		return code
	}
	const usage = "usage: ownci flight begin -run <id> | put -run <id> -name <fact> -from <file|-> | get -run <id> -name <fact> -to <file> | end | expire  [-store <folder>]"
	if len(args) == 0 {
		return refuse(2, usage)
	}
	verb := args[0]
	fl := flag.NewFlagSet("flight "+verb, flag.ContinueOnError)
	fl.SetOutput(stderr)
	store := fl.String("store", defaultFlightStore, "the store folder (an absolute path)")
	run := fl.String("run", "", "begin, put, get: the id of the run the store belongs to")
	name := fl.String("name", "", "the fact's name")
	from := fl.String("from", "", "put: the file to keep, - for stdin")
	to := fl.String("to", "", "get: the file to write")
	if err := fl.Parse(args[1:]); err != nil {
		return 2
	}
	if fl.NArg() != 0 {
		return refuse(2, usage)
	}
	if !filepath.IsAbs(*store) {
		return refuse(2, "-store %q is not an absolute path", *store)
	}
	*store = filepath.Clean(*store)
	if verb != "end" && verb != "expire" && (!flightNameRE.MatchString(*run) || len(*run) > maxRunID) {
		return refuse(2, "-run %q is not a run id (letters, digits, '.', '_', '-', at most %d): the store belongs to one run", *run, maxRunID)
	}
	switch verb {
	case "begin":
		if *name != "" || *from != "" || *to != "" {
			return refuse(2, usage)
		}
		return flightBegin(*store, *run, stdout, refuse)
	case "put":
		if *from == "" || *to != "" {
			return refuse(2, usage)
		}
		return flightPut(*store, *run, *name, *from, stdin, refuse)
	case "get":
		if *to == "" || *to == "-" || *from != "" {
			return refuse(2, usage)
		}
		return flightGet(*store, *run, *name, *to, refuse)
	case "end":
		if *run != "" || *name != "" || *from != "" || *to != "" {
			return refuse(2, usage)
		}
		return flightEnd(*store, stdout, refuse)
	case "expire":
		if *run != "" || *name != "" || *from != "" || *to != "" {
			return refuse(2, usage)
		}
		return flightExpire(*store, time.Now(), stdout, refuse)
	}
	return refuse(2, usage)
}

// flightBegin makes the store of one run, and refuses (exit 2) a store that is already there,
// without touching it.
func flightBegin(store, run string, stdout io.Writer, refuse func(int, string, ...any) int) int {
	dir := filepath.Dir(store)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return refuse(1, "the folder of the flight store %s cannot be made: %v", store, err)
	}
	if err := checkParent(dir); err != nil {
		return refuse(2, "the flight store: %v", err)
	}
	if _, err := os.Lstat(store); !errors.Is(err, fs.ErrNotExist) {
		if err != nil {
			return refuse(1, "the flight store %s cannot be looked at: %v", store, err)
		}
		return refuse(2, "%s", staleStore(store))
	}
	if err := os.Mkdir(store, 0o700); err != nil {
		if errors.Is(err, fs.ErrExist) {
			return refuse(2, "%s", staleStore(store))
		}
		return refuse(1, "the flight store %s cannot be made: %v", store, err)
	}
	r, err := openStore(store)
	if err != nil {
		_ = os.Remove(store)
		return refuse(2, "the flight store: %v", err)
	}
	defer func() { _ = r.Close() }()
	w, err := r.OpenFile(runRecord, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o400)
	if err == nil {
		_, err = fmt.Fprintf(w, "run %s\nbegun %s\n", run, time.Now().UTC().Format(time.RFC3339))
		if cerr := w.Close(); err == nil {
			err = cerr
		}
	}
	if err != nil {
		_ = r.Remove(runRecord)
		_ = os.Remove(store)
		return refuse(1, "the flight store %s cannot record its run: %v", store, err)
	}
	_, _ = fmt.Fprintf(stdout, "ownci flight: began the flight store %s for run %s\n", store, run)
	return 0
}

func flightPut(store, run, name, from string, stdin io.Reader, refuse func(int, string, ...any) int) int {
	if !flightNameRE.MatchString(name) {
		return refuse(2, "%q is not a fact name (letters, digits, '.', '_', '-')", name)
	}
	src := stdin
	if from != "-" {
		f, err := os.Open(filepath.Clean(from))
		if err != nil {
			return refuse(1, "%s cannot be kept: %v", name, err)
		}
		defer func() { _ = f.Close() }()
		src = f
	}
	r, err := openStore(store)
	if errors.Is(err, fs.ErrNotExist) {
		return refuse(2, "there is no flight store at %s: its run begins it first (ownci flight begin -store %s -run <id>): %s not kept", store, store, name)
	}
	if err != nil {
		return refuse(2, "the flight store: %v", err)
	}
	defer func() { _ = r.Close() }()
	if err := belongs(r, store, run); err != nil {
		return refuse(2, "%v: %s not kept", err, name)
	}
	tmp := tmpName(name)
	_ = r.Remove(tmp)
	w, err := r.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o400)
	if err != nil {
		return refuse(1, "%s cannot be kept in %s: %v", name, store, err)
	}
	n, err := io.Copy(w, io.LimitReader(src, maxFact+1))
	if cerr := w.Close(); err == nil {
		err = cerr
	}
	switch {
	case err != nil:
		_ = r.Remove(tmp)
		return refuse(1, "%s cannot be kept in %s: %v", name, store, err)
	case n == 0 || n > maxFact:
		_ = r.Remove(tmp)
		return refuse(2, "%s is empty or larger than %d bytes: not kept", name, maxFact)
	}
	if err := r.Rename(tmp, name); err != nil {
		_ = r.Remove(tmp)
		return refuse(1, "%s cannot be kept in %s: %v", name, store, err)
	}
	return 0
}

func flightGet(store, run, name, to string, refuse func(int, string, ...any) int) int {
	if !flightNameRE.MatchString(name) {
		return refuse(2, "%q is not a fact name (letters, digits, '.', '_', '-')", name)
	}
	r, err := openStore(store)
	if errors.Is(err, fs.ErrNotExist) {
		return refuse(flightAbsent, "%s is not in the flight store: there is no store at %s", name, store)
	}
	if err != nil {
		return refuse(2, "the flight store: %v", err)
	}
	defer func() { _ = r.Close() }()
	if err := belongs(r, store, run); err != nil {
		return refuse(2, "%v, the run this one follows: %s not taken", err, name)
	}
	f, err := r.Open(name)
	if errors.Is(err, fs.ErrNotExist) {
		return refuse(flightAbsent, "%s is not in the flight store %s", name, store)
	}
	if err != nil {
		return refuse(1, "%s cannot be read from %s: %v", name, store, err)
	}
	defer func() { _ = f.Close() }()
	if fi, err := f.Stat(); err != nil || !fi.Mode().IsRegular() {
		return refuse(2, "%s in %s is not a file", name, store)
	}
	w, err := os.CreateTemp(filepath.Dir(to), "."+filepath.Base(to)+".*")
	if err != nil {
		return refuse(1, "%s cannot be written to %s: %v", name, to, err)
	}
	_, err = io.Copy(w, io.LimitReader(f, maxFact))
	if cerr := w.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(w.Name(), to)
	}
	if err != nil {
		_ = os.Remove(w.Name())
		return refuse(1, "%s cannot be written to %s: %v", name, to, err)
	}
	return 0
}

func flightEnd(store string, stdout io.Writer, refuse func(int, string, ...any) int) int {
	r, err := openStore(store)
	if errors.Is(err, fs.ErrNotExist) {
		_, _ = fmt.Fprintf(stdout, "ownci flight: there is no flight store at %s\n", store)
		return 0
	}
	if err != nil {
		return refuse(2, "the flight store: %v", err)
	}
	defer func() { _ = r.Close() }()
	d, err := r.Open(".")
	if err != nil {
		return refuse(1, "the flight store %s cannot be listed: %v", store, err)
	}
	ents, err := d.ReadDir(-1)
	_ = d.Close()
	if err != nil {
		return refuse(1, "the flight store %s cannot be listed: %v", store, err)
	}
	for _, e := range ents {
		if !e.Type().IsRegular() || !storeEntryOK(e.Name()) {
			return refuse(2, "the flight store %s holds %q, which is not a fact: nothing removed", store, e.Name())
		}
	}
	for _, e := range ents {
		if err := shredFact(r, e.Name()); err != nil {
			return refuse(1, "%s in %s cannot be removed: %v", e.Name(), store, err)
		}
	}
	if err := os.Remove(store); err != nil {
		return refuse(1, "the flight store %s cannot be removed: %v", store, err)
	}
	_, _ = fmt.Fprintf(stdout, "ownci flight: removed the flight store %s (%d files, overwritten first)\n", store, len(ents))
	return 0
}

// flightExpire shreds every login of loginsBeside and loginsInStore that has lain there, as it is,
// for longer than loginLife, and says so. The store and its other facts stay: they are the evidence
// of a flight that did not finish, and hold no key. The age is the time of the last change of the
// file or its state (ctime), which no copy that keeps an old time can set back. Nothing there: silent.
func flightExpire(store string, now time.Time, stdout io.Writer, refuse func(int, string, ...any) int) int {
	dir := filepath.Dir(store)
	if _, err := os.Lstat(dir); errors.Is(err, fs.ErrNotExist) {
		return 0
	}
	if err := checkParent(dir); err != nil {
		return refuse(2, "the logins of a flight: %v", err)
	}
	r, err := os.OpenRoot(dir)
	if err != nil {
		return refuse(1, "%s cannot be opened: %v", dir, err)
	}
	defer func() { _ = r.Close() }()
	places := loginsBeside
	for _, n := range loginsInStore {
		places = append(places[:len(places):len(places)], filepath.Base(store)+"/"+n)
	}
	code := 0
	for _, place := range places {
		gone := 0
		err := fs.WalkDir(r.FS(), place, func(name string, d fs.DirEntry, err error) error {
			if errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			if err != nil {
				return err
			}
			if !d.Type().IsRegular() {
				return nil
			}
			fi, err := d.Info()
			if errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			if err != nil {
				return err
			}
			st, ok := fi.Sys().(*syscall.Stat_t)
			if !ok || now.Sub(time.Unix(st.Ctim.Unix())) <= loginLife {
				return nil
			}
			if err := shredFact(r, name); err != nil {
				return err
			}
			gone++
			return nil
		})
		if gone > 0 {
			_, _ = fmt.Fprintf(stdout, "ownci flight: shredded %s/%s (%d files): nobody ended it for %d hours; an installation whose judgment needed it is not judged any more\n", dir, place, gone, int(loginLife.Hours()))
		}
		if err != nil {
			code = refuse(1, "%s/%s is older than %d hours and could not be shredded: %v", dir, place, int(loginLife.Hours()), err)
		}
	}
	return code
}

// shredFact overwrites a fact with zeros, then removes it.
func shredFact(r *os.Root, name string) error {
	if err := r.Chmod(name, 0o600); err != nil {
		return err
	}
	f, err := r.OpenFile(name, os.O_WRONLY, 0)
	if err != nil {
		return err
	}
	fi, err := f.Stat()
	if err == nil {
		_, err = f.Write(make([]byte, fi.Size()))
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	return r.Remove(name)
}
