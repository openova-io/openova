package main

import (
	"os"
	"strings"
	"testing"
)

// The image cortex runs from holds the two binaries (the processes and the fetch Job's program)
// and the CA bundle and nothing else: no shell, no package manager, no other file, as the image
// of products/ops-records. A pod of the release or a fetch Job that
// is broken into finds no program to run, so the stage it runs is read here whole, every line, and
// any other base, RUN, ADD, SHELL, COPY or user fails.
var runtimeStage = []string{
	"FROM scratch",
	"COPY --from=build /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/",
	"COPY --from=build /cortex /cortex",
	"COPY --from=build /cortex-fetch /cortex-fetch",
	"USER 65534:65534",
	`ENTRYPOINT ["/cortex"]`,
}

func TestTheImageHasNoShellAndNoPackageManager(t *testing.T) {
	b, err := os.ReadFile("../../Containerfile")
	if err != nil {
		t.Fatal(err)
	}
	stage := finalStage(string(b))
	if strings.Join(stage, "\n") != strings.Join(runtimeStage, "\n") {
		t.Fatalf("the final stage of products/cortex/Containerfile is\n%s\nwant exactly\n%s",
			strings.Join(stage, "\n"), strings.Join(runtimeStage, "\n"))
	}
}

// finalStage returns the instructions from the last FROM to the end, comments and empty lines
// dropped, a line ending in a backslash joined with the next, spaces collapsed.
func finalStage(text string) []string {
	var lines []string
	cont := ""
	for _, l := range strings.Split(text, "\n") {
		l = strings.TrimSpace(l)
		if cont == "" && (l == "" || strings.HasPrefix(l, "#")) {
			continue
		}
		if strings.HasSuffix(l, "\\") {
			cont += strings.TrimSuffix(l, "\\") + " "
			continue
		}
		lines = append(lines, strings.Join(strings.Fields(cont+l), " "))
		cont = ""
	}
	if cont != "" {
		lines = append(lines, strings.Join(strings.Fields(cont), " "))
	}
	last := 0
	for i, l := range lines {
		if strings.HasPrefix(strings.ToUpper(l), "FROM ") {
			last = i
		}
	}
	return lines[last:]
}

func TestFinalStageReadsTheLastStageWhole(t *testing.T) {
	for _, c := range []struct{ name, text, want string }{
		{"two stages", "FROM a AS build\nRUN x\n\n# c\nFROM scratch\nUSER 1:1\n", "FROM scratch|USER 1:1"},
		{"a joined line", "FROM scratch\nRUN a \\\n  b\n", "FROM scratch|RUN a b"},
		{"a lower-case from", "FROM a\nfrom alpine\nRUN apk add bash\n", "from alpine|RUN apk add bash"},
	} {
		if got := strings.Join(finalStage(c.text), "|"); got != c.want {
			t.Errorf("%s: got %q, want %q", c.name, got, c.want)
		}
	}
}
