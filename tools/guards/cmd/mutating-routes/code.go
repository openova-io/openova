package main

import (
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
)

// inputError says that an input is missing or cannot be read: exit code 2, no judgement.
type inputError struct{ text string }

func (e inputError) Error() string { return e.text }

func unreadable(format string, args ...any) error { return inputError{fmt.Sprintf(format, args...)} }

func readText(root, relative string) (string, error) {
	data, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(relative))) // #nosec G304 -- a file of the checkout under judgement
	if err != nil {
		return "", unreadable("%s: cannot be read: %v", relative, err)
	}
	return string(data), nil
}

// goFile is one .go file and its lines without those that start with //.
type goFile struct {
	path  string
	lines []string
}

// goFiles reads the .go files under folder, tests excepted. A folder that is absent has none.
func goFiles(root, folder string) ([]goFile, error) {
	var out []goFile
	err := filepath.WalkDir(filepath.Join(root, filepath.FromSlash(folder)), func(full string, d fs.DirEntry, err error) error {
		if err != nil {
			if os.IsNotExist(err) {
				return nil
			}
			return err
		}
		name := d.Name()
		if d.IsDir() {
			if name == "node_modules" || name == ".terraform" {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			return nil
		}
		relative, err := filepath.Rel(root, full)
		if err != nil {
			return err
		}
		relative = filepath.ToSlash(relative)
		text, err := readText(root, relative)
		if err != nil {
			return err
		}
		file := goFile{path: relative}
		for _, line := range strings.Split(text, "\n") {
			if !strings.HasPrefix(strings.TrimSpace(line), "//") {
				file.lines = append(file.lines, line)
			}
		}
		out = append(out, file)
		return nil
	})
	if err != nil {
		if _, ok := err.(inputError); ok {
			return nil, err
		}
		return nil, unreadable("%s: cannot be read: %v", folder, err)
	}
	return out, nil
}

type routeSet map[route]bool

func (s routeSet) sorted() []route {
	out := make([]route, 0, len(s))
	for r := range s {
		out = append(out, r)
	}
	slices.SortFunc(out, func(a, b route) int { return strings.Compare(a.method+" "+a.path, b.method+" "+b.path) })
	return out
}

func sortedKeys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for key := range m {
		out = append(out, key)
	}
	slices.Sort(out)
	return out
}

// constantsOf collects the string constants of the files: a name with more than one value is ambiguous.
func constantsOf(files []goFile) map[string][]string {
	out := map[string][]string{}
	for _, file := range files {
		for _, line := range file.lines {
			if m := stringConstant.FindStringSubmatch(line); m != nil && !slices.Contains(out[m[1]], m[2]) {
				out[m[1]] = append(out[m[1]], m[2])
			}
		}
	}
	return out
}

// handlerRoutes is rule 4 for a component of methodInHandler.
func handlerRoutes(files []goFile, found routeSet) error {
	constants := constantsOf(files)
	for _, file := range files {
		for _, line := range file.lines {
			calls := registrationPath.FindAllStringSubmatch(line, -1)
			if len(calls) != len(registrationCall.FindAllString(line, -1)) {
				return unreadable("%s: the path of this registration cannot be read: %s", file.path, strings.TrimSpace(line))
			}
			for _, call := range calls {
				text, constant := call[1], call[2]
				if constant != "" {
					values := constants[constant[strings.LastIndex(constant, ".")+1:]]
					if len(values) != 1 {
						return unreadable("%s: %s is not one string constant of the folder: %s", file.path, constant, strings.TrimSpace(line))
					}
					text = values[0]
				}
				words := strings.Fields(text)
				if len(words) == 1 && !slices.Contains(probes, words[0]) {
					found[route{"POST", words[0]}] = true
				} else if len(words) == 2 && slices.Contains(httpMethods, words[0]) {
					found[route{words[0], words[1]}] = true
				}
			}
			for _, m := range servedPrefix.FindAllStringSubmatch(line, -1) {
				found[route{"POST", m[1]}] = true
			}
		}
	}
	return nil
}

// firstArgument is the text of a call up to the first comma outside a string and outside brackets.
func firstArgument(rest string) string {
	quoted, depth := false, 0
	for n, char := range rest {
		switch {
		case char == '"':
			quoted = !quoted
		case quoted:
		case strings.ContainsRune("([{", char):
			depth++
		case strings.ContainsRune(")]}", char):
			depth--
		case char == ',' && depth == 0:
			return strings.TrimSpace(rest[:n])
		}
	}
	return strings.TrimSpace(rest)
}

// strictRoutes is rule 4 for a component of everyRegistration.
func strictRoutes(component string, files []goFile, found routeSet) (failures []string, err error) {
	constants := constantsOf(files)
	for _, file := range files {
		var named []string
		for _, h := range handled {
			if h.file != file.path {
				continue
			}
			named = append(named, h.text)
			if !slices.ContainsFunc(file.lines, func(line string) bool { return strings.Contains(line, h.text) }) {
				failures = append(failures, fmt.Sprintf("FAIL rule 4: %s: %s no longer holds %s, which handled of %s names",
					component, file.path, h.text, source))
				continue
			}
			for _, r := range h.routes {
				found[r] = true
			}
		}
		unread := func(line string) {
			failures = append(failures, fmt.Sprintf("FAIL rule 4: %s: %s has a registration that this guard cannot read; "+
				"name it in handled of %s with its routes and the reason: %s", component, file.path, source, strings.TrimSpace(line)))
		}
		chi := slices.ContainsFunc(file.lines, func(line string) bool { return strings.Contains(line, `"github.com/go-chi/chi`) })
		var above [][2]string // the indent and the path of each r.Route around the line
		for _, line := range file.lines {
			var arguments []string
			for _, call := range registrationCall.FindAllStringIndex(line, -1) {
				arguments = append(arguments, firstArgument(line[call[1]:]))
			}
			if slices.ContainsFunc(arguments, func(a string) bool { return slices.Contains(named, a) }) {
				continue
			}
			read, err := stringRoutes(component, file.path, line, constants)
			if err != nil {
				return nil, err
			}
			maps.Copy(found, read)
			for _, a := range arguments {
				// A job handler has the same name, and takes its context first.
				if len(read) == 0 && !readsOnly.MatchString(a) && a != "ctx" && !slices.Contains(probes, strings.Trim(a, `"`)) {
					unread(line)
				}
			}
			if !chi {
				continue
			}
			if len(above) > 0 && strings.HasPrefix(line, above[len(above)-1][0]+"}") {
				above = above[:len(above)-1]
			}
			methods, readable := chiMethod.FindAllStringSubmatch(line, -1), 0
			if m := chiRoute.FindStringSubmatch(line); m != nil {
				above = append(above, [2]string{m[1], m[2]})
				readable++
			}
			prefix := ""
			for _, a := range above {
				prefix += a[1]
			}
			for _, m := range methods {
				found[route{strings.ToUpper(m[1]), prefix + m[2]}] = true
				readable++
			}
			if len(chiCall.FindAllString(line, -1)) != readable &&
				!slices.ContainsFunc(named, func(text string) bool { return strings.Contains(line, text) }) {
				unread(line)
			}
		}
	}
	return failures, nil
}

// stringRoutes reads the routes that one line writes as strings.
func stringRoutes(component, file, line string, constants map[string][]string) (routeSet, error) {
	read := routeSet{}
	for _, m := range wholeString.FindAllStringSubmatch(line, -1) {
		read[route{m[1], m[2]}] = true
	}
	for _, m := range methodAndConstant.FindAllStringSubmatch(line, -1) {
		values := constants[m[2]]
		if len(values) != 1 {
			return nil, unreadable("%s: %s is not one string constant of %s: %s", file, m[2], component, strings.TrimSpace(line))
		}
		read[route{m[1], values[0]}] = true
	}
	for _, m := range methodConstant.FindAllStringSubmatch(line, -1) {
		if method := strings.ToUpper(m[1] + m[2]); slices.Contains(httpMethods, method) {
			read[route{method, m[3]}] = true
		}
	}
	return read, nil
}

// owners maps each folder of folders to its component.
func owners() map[string]string {
	out := map[string]string{}
	for component, list := range folders {
		for _, folder := range list {
			out[folder] = component
		}
	}
	return out
}

// folderOf is the longest of the known folders that holds file, or "".
func folderOf(file string, known []string) string {
	best := ""
	for _, folder := range known {
		if strings.HasPrefix(file, folder+"/") && len(folder) > len(best) {
			best = folder
		}
	}
	return best
}

// unknownServers is rule 6.
func unknownServers(root string) ([]string, error) {
	known := append(sortedKeys(owners()), sortedKeys(otherServers)...)
	unknown, served := map[string]bool{}, map[string]bool{}
	for _, tree := range serverTrees {
		files, err := goFiles(root, tree)
		if err != nil {
			return nil, err
		}
		for _, file := range files {
			if !slices.ContainsFunc(file.lines, serverText.MatchString) {
				continue
			}
			if folder := folderOf(file.path, known); folder != "" {
				served[folder] = true
			} else {
				unknown[path.Dir(file.path)] = true
			}
		}
	}
	var out []string
	for _, folder := range sortedKeys(unknown) {
		out = append(out, fmt.Sprintf("FAIL rule 6: %s has an HTTP server that this guard does not know; add it to folders "+
			"(its routes are read) or to otherServers with the reason, in %s", folder, source))
	}
	for _, folder := range sortedKeys(otherServers) {
		info, err := os.Stat(filepath.Join(root, filepath.FromSlash(folder)))
		if err == nil && info.IsDir() && !served[folder] {
			out = append(out, fmt.Sprintf("FAIL rule 6: %s has no HTTP server any more; take it out of otherServers in %s", folder, source))
		}
	}
	return out, nil
}

// codeRoutes is rule 4: the routes that each component read from code registers.
func codeRoutes(root string) (map[string]routeSet, []string, error) {
	found := map[string]routeSet{"catalyst-api": {}}
	text, err := readText(root, golden)
	if err != nil {
		return nil, nil, err
	}
	for _, line := range strings.Split(text, "\n") {
		if words := strings.Fields(line); len(words) >= 2 && slices.Contains(httpMethods, words[0]) {
			found["catalyst-api"][route{words[0], words[1]}] = true
		}
	}
	var failures []string
	known := sortedKeys(owners())
	for _, component := range sortedKeys(folders) {
		found[component] = routeSet{}
		var sources []goFile
		for _, folder := range folders[component] {
			files, err := goFiles(root, folder)
			if err != nil {
				return nil, nil, err
			}
			for _, file := range files {
				if folderOf(file.path, known) == folder {
					sources = append(sources, file)
				}
			}
		}
		for _, file := range sources {
			for _, line := range file.lines {
				for _, m := range registration.FindAllStringSubmatch(line, -1) {
					found[component][route{m[1], m[2]}] = true
				}
			}
		}
		if slices.Contains(methodInHandler, component) {
			if err := handlerRoutes(sources, found[component]); err != nil {
				return nil, nil, err
			}
		}
		if slices.Contains(everyRegistration, component) {
			more, err := strictRoutes(component, sources, found[component])
			if err != nil {
				return nil, nil, err
			}
			failures = append(failures, more...)
		}
	}
	return found, failures, nil
}
