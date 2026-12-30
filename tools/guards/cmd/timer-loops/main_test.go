package main

import (
	"bytes"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func tree(t *testing.T, files map[string]string) string {
	t.Helper()
	root := t.TempDir()
	for path, text := range files {
		full := filepath.Join(root, path)
		if err := os.MkdirAll(filepath.Dir(full), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

func TestWaitsInALoop(t *testing.T) {
	for _, c := range []struct {
		name, text string
		want       []int
	}{
		{"time.After in a select", "func s() {\n\tfor {\n\t\tselect {\n\t\tcase <-time.After(d):\n\t\t}\n\t}\n}", []int{6}},
		{"a new timer each time", "func s() {\n\tfor range x {\n\t\tt := time.NewTimer(d)\n\t\t<-t.C\n\t}\n}", []int{5}},
		{"one timer that is set again", "func s() {\n\tt := time.NewTimer(d)\n\tfor range t.C {\n\t\tt.Reset(d)\n\t}\n}", []int{6}},
		{"the post statement of the loop", "func s() {\n\tfor ; !done(); <-time.After(d) {\n\t}\n}", []int{4}},
		{"nested loops: one wait", "func s() {\n\tfor {\n\t\tfor {\n\t\t\t<-time.After(d)\n\t\t}\n\t}\n}", []int{6}},
		{"a method that waits for its parameter", "func (c *C) rest(q chan struct{}, d time.Duration) {\n\tt := time.NewTimer(d)\n\t<-t.C\n}\nfunc (c *C) s() {\n\tfor {\n\t\tc.rest(q, d)\n\t}\n}", []int{9}},
		{"a function that hands its duration on", "func a(d time.Duration) { b(d) }\nfunc b(d time.Duration) { <-time.After(d) }\nfunc s() {\n\tfor {\n\t\ta(1)\n\t}\n}", []int{7}},
		{"a function literal", "func s() {\n\twait := func(d time.Duration) { <-time.After(jitter(d)) }\n\tfor {\n\t\twait(1)\n\t}\n}", []int{6}},
		{"two methods of one name that both wait", "func (a A) w(d time.Duration) { <-time.After(d) }\nfunc (b B) w(q int, d time.Duration) { <-time.After(d) }\nfunc s() {\n\tfor {\n\t\ta.w(1)\n\t\tb.w(q, 1)\n\t}\n}", []int{7, 8}},
		{"time.After under another name", "func s(c *C) {\n\tc.After = time.After\n\tfor {\n\t\t<-c.After(d)\n\t}\n}", []int{6}},

		{"a single timeout", "func s() {\n\tselect {\n\tcase <-q:\n\tcase <-time.After(d):\n\t}\n}", nil},
		{"a deadline before the loop, a literal in its header", "func s() {\n\tend := time.After(d)\n\tfor range []T{{1}, {2}} {\n\t\t<-end\n\t}\n\t<-time.After(d)\n}", nil},
		{"a call that gives the loop its range", "func s() {\n\tfor range time.After(d) {\n\t}\n}", nil},
		{"a comment and a string", "func s() {\n\tfor {\n\t\tsay(\"time.After(d)\") // time.After(d)\n\t}\n}", nil},
		{"a function whose timeout is its own", "func ask(d time.Duration) { <-time.After(limit) }\nfunc s() {\n\tfor {\n\t\task(1)\n\t}\n}", nil},
		{"a method of the same name with other parameters", "func Wait(q int, d time.Duration) { <-time.After(d) }\nfunc s() {\n\tfor {\n\t\twg.Wait()\n\t}\n}", nil},
		{"After of a point in time, beside a clock with a field After", "func s(c *C) {\n\tc.After = time.After\n\tfor {\n\t\tif now().After(end) {\n\t\t}\n\t}\n}", nil},
		{"Reset of something else", "func s() {\n\tt := time.NewTimer(d)\n\tfor {\n\t\tbuf.Reset()\n\t}\n}", nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			got, err := scan(tree(t, map[string]string{"a/x.go": "package a\n\n" + c.text + "\n"}))
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got["a/x.go"], c.want) {
				t.Fatalf("lines %v, want %v", got["a/x.go"], c.want)
			}
		})
	}
}

func TestTheNamesOfAPackageStayInItsFolder(t *testing.T) {
	loop := "package a\n\nfunc s() {\n\tfor {\n\t\trest(1)\n\t}\n}\n"
	got, err := scan(tree(t, map[string]string{
		"a/rest.go": "package a\n\nimport clock \"time\"\n\nfunc rest(d clock.Duration) { <-clock.After(d) }\n",
		"a/loop.go": loop, "b/loop.go": loop, "a/loop_test.go": loop, "node_modules/a/x.go": "not Go",
	}))
	if want := map[string][]int{"a/loop.go": {5}}; err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, %v; want %v", got, err, want)
	}
}

func TestATreeThatCannotBeReadIsNoAnswer(t *testing.T) {
	broken := tree(t, map[string]string{"x.go": "package x\n\nfunc s( {\n"})
	for _, args := range [][]string{{broken}, {filepath.Join(broken, "none")}, {}} {
		var out, said bytes.Buffer
		if code := run(args, &out, &said); code != 2 || out.Len() != 0 || said.Len() == 0 {
			t.Errorf("%v: exit %d, output %q, message %q", args, code, out.String(), said.String())
		}
	}
	var out bytes.Buffer
	if code := run([]string{tree(t, nil)}, &out, &out); code != 0 || strings.TrimSpace(out.String()) != "{}" {
		t.Errorf("an empty tree: exit %d, %q", code, out.String())
	}
}
