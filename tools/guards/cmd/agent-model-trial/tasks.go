package main

import (
	"bytes"
	"context"
	"embed"
	"encoding/json"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"
)

//go:embed tasks/*.json
var taskFiles embed.FS

const taskSchema = "openova.io/agent-model-trial/v1"

// task is one piece of work. The agent sees the prompt and the files, never the
// checks and never the reference, which only shows that the checks can be met.
type task struct {
	Schema    string            `json:"schema"`
	ID        string            `json:"id"`
	Title     string            `json:"title"`
	Prompt    string            `json:"prompt"`
	Files     map[string]string `json:"files"`
	Checks    []check           `json:"checks"`
	Reference map[string]string `json:"reference"`
}

// check writes its files into the work folder and runs a program there. It holds
// when the program ends with 0 and prints exactly stdout.
type check struct {
	Files  map[string]string `json:"files"`
	Run    []string          `json:"run"`
	Stdin  string            `json:"stdin"`
	Stdout string            `json:"stdout"`
}

func loadTasks() ([]task, error) {
	entries, err := taskFiles.ReadDir("tasks")
	if err != nil {
		return nil, err
	}
	var out []task
	for _, e := range entries {
		b, err := taskFiles.ReadFile(path.Join("tasks", e.Name()))
		if err != nil {
			return nil, err
		}
		var k task
		dec := json.NewDecoder(bytes.NewReader(b))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&k); err != nil {
			return nil, fmt.Errorf("%s: %w", e.Name(), err)
		}
		if k.Schema != taskSchema || k.ID+".json" != e.Name() || k.Title == "" || k.Prompt == "" || len(k.Checks) == 0 || len(k.Reference) == 0 {
			return nil, fmt.Errorf("%s: schema, id (the file's name), title, prompt, checks and reference are needed", e.Name())
		}
		for _, c := range k.Checks {
			if len(c.Run) == 0 {
				return nil, fmt.Errorf("%s: a check runs nothing", e.Name())
			}
		}
		out = append(out, k)
	}
	return out, nil
}

// writeFiles replaces what lies at a name, also a link that a run left there.
func writeFiles(dir string, files map[string]string) error {
	for name, content := range files {
		if !filepath.IsLocal(name) {
			return fmt.Errorf("the file %q lies outside the work folder", name)
		}
		p := filepath.Join(dir, name)
		if err := os.RemoveAll(p); err != nil {
			return err
		}
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			return err
		}
		if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
			return err
		}
	}
	return nil
}

// judge returns nil when every check holds in the folder.
func (k task) judge(ctx context.Context, dir string, env []string) error {
	for i, c := range k.Checks {
		if err := writeFiles(dir, c.Files); err != nil {
			return fmt.Errorf("check %d: %w", i+1, err)
		}
		out, err := inGroup(ctx, 30*time.Second, dir, env, c.Stdin, c.Run...)
		if err != nil {
			return fmt.Errorf("check %d (%s): %w", i+1, strings.Join(c.Run, " "), err)
		}
		if string(out) != c.Stdout {
			return fmt.Errorf("check %d (%s): printed %q", i+1, strings.Join(c.Run, " "), tail(out))
		}
	}
	return nil
}
