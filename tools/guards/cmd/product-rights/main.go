// Command product-rights compares the rights file of the products' door with
// what is in force (SEC-635).
//
// The rights file is a values file of products/catalyst/chart whose value
// productDoor lists each product with its Organization and Environment. A line
// gives the product two rights, to store its own outside key and to order an
// item of its own. In force are the objects of a cluster or of a render. The
// guard fails when
//
//	R1  the file itself lists a product twice, or a line has another key than
//	    name, organization and environment, or an empty one;
//	R2  the API does not carry exactly the products of the file;
//	R3  the ServiceAccount of the door is missing while a product is listed,
//	    or exists while none is;
//	R4  a RoleBinding or ClusterRoleBinding gives the account a right in the
//	    cluster, by its name, its user name or the group of its namespace;
//	R5  a Secret holds a fixed token of the account;
//	R6  another setting of a Deployment names the account, so that another
//	    list admits it too.
//
// Usage:
//
//	product-rights [-root DIR]
//	product-rights -rights VALUES.yaml -in-force OBJECTS.json
//
// Without the two flags it judges the tree: the chart rendered with its default
// and with a list of two products, and the raw Kustomize copy of the API's
// Deployment. With them it judges an installation: OBJECTS is the output of
// kubectl get -o json (Deployments, ServiceAccounts, RoleBindings,
// ClusterRoleBindings). Exit 0: equal; 1: a finding; 2: nothing was measured.
package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
)

const (
	chart     = "products/catalyst/chart"
	kustomize = chart + "/templates/api-deployment-kustomize.yaml"
	namespace = "catalyst-system"
	account   = "catalyst-product-door"
	rightsEnv = "CATALYST_PRODUCT_RIGHTS"
)

// twoProducts is the list the chart is rendered with beside its default.
const twoProducts = `productDoor:
  products:
    - {name: shop, organization: acme, environment: acme-prod}
    - {name: maps, organization: globex, environment: globex-prod}
`

type obj = map[string]any

func main() { os.Exit(run(os.Args[1:], os.Stdout, os.Stderr)) }

func run(args []string, out, errw io.Writer) int {
	flags := flag.NewFlagSet("product-rights", flag.ContinueOnError)
	flags.SetOutput(errw)
	root := flags.String("root", "", "the repository root (default: the top of the Git tree of the working folder)")
	rights := flags.String("rights", "", "the rights file of an installation: a values file with productDoor")
	inForce := flags.String("in-force", "", "the objects of that installation, as kubectl get -o json prints them")
	if err := flags.Parse(args); err != nil {
		return 2
	}
	var bad, compared int
	var err error
	switch {
	case (*rights == "") != (*inForce == ""):
		err = fmt.Errorf("-rights and -in-force belong together")
	case *rights != "":
		bad, err = compareFiles(out, *rights, *inForce)
		compared = 1
	default:
		bad, compared, err = compareTree(out, *root)
	}
	if err != nil {
		say(errw, "product-rights: %v: nothing was measured\n", err)
		return 2
	}
	if bad > 0 {
		say(out, "product-rights: %d findings. The value productDoor of %s is the one file of the rights of the products; change them there and let the delivery put them in force.\n", bad, chart)
		return 1
	}
	say(out, "product-rights: OK, %d comparisons: what is in force is what the rights file says\n", compared)
	return 0
}

// compareFiles judges an installation: its rights file and its objects.
func compareFiles(out io.Writer, rights, inForce string) (int, error) {
	file, err := os.ReadFile(rights) // #nosec G304 -- the file the caller names
	if err != nil {
		return 0, err
	}
	text, err := os.ReadFile(inForce) // #nosec G304 -- the file the caller names
	if err != nil {
		return 0, err
	}
	return compare(out, "the installation", file, text, true)
}

// compareTree judges the two renders of the chart and the Kustomize copy.
func compareTree(out io.Writer, root string) (bad, compared int, err error) {
	if root == "" {
		top, err := tool(nil, ".", "git", "rev-parse", "--show-toplevel")
		if err != nil {
			return 0, 0, err
		}
		root = strings.TrimSpace(string(top))
	}
	defaults, err := os.ReadFile(filepath.Join(root, chart, "values.yaml")) // #nosec G304 -- a file of the tree
	if err != nil {
		return 0, 0, err
	}
	raw, err := os.ReadFile(filepath.Join(root, kustomize)) // #nosec G304 -- a file of the tree
	if err != nil {
		return 0, 0, err
	}
	if _, err := tool(nil, root, "bash", filepath.Join("scripts", "helm-dep.sh"), "build", chart); err != nil {
		return 0, 0, err
	}
	for _, c := range []struct {
		what         string
		file, values string
		objects      []byte
	}{
		{"the chart with its default", string(defaults), "", nil},
		{"the chart with two products", twoProducts, twoProducts, nil},
		{"the Kustomize copy", string(defaults), "", raw},
	} {
		if c.objects == nil {
			c.objects, err = tool([]byte(c.values), root, "helm", "template", "product-rights", chart, "--namespace", namespace, "-f", "-")
			if err != nil {
				return 0, 0, err
			}
		}
		n, err := compare(out, c.what, []byte(c.file), c.objects, false)
		if err != nil {
			return 0, 0, fmt.Errorf("%s: %w", c.what, err)
		}
		bad += n
		compared++
	}
	return bad, compared, nil
}

// compare judges the objects against the rights file. Objects of a live
// cluster hold each kind the rules read, or nothing was measured.
func compare(out io.Writer, what string, file, objects []byte, live bool) (int, error) {
	values, err := documents(file)
	if err != nil {
		return 0, err
	}
	if len(values) != 1 {
		return 0, fmt.Errorf("the rights file holds %d documents, not one", len(values))
	}
	door, ok := values[0]["productDoor"].(obj)
	if !ok {
		return 0, fmt.Errorf("the rights file has no value productDoor")
	}
	found := checkFile(door)
	docs, err := documents(objects)
	if err != nil {
		return 0, err
	}
	docs = flatten(docs)
	if live {
		seen := map[string]bool{}
		for _, d := range docs {
			seen[str(d, "kind")] = true
		}
		for _, k := range []string{"Deployment", "ServiceAccount", "RoleBinding", "ClusterRoleBinding"} {
			if !seen[k] {
				return 0, fmt.Errorf("the objects hold no %s", k)
			}
		}
	}
	more, err := judge(door, docs)
	if err != nil {
		return 0, err
	}
	found = append(found, more...)
	for _, f := range found {
		say(out, "FAIL %s: %s\n", what, f)
	}
	return len(found), nil
}

// checkFile holds rule R1.
func checkFile(door obj) []string {
	var found []string
	if len(door) != 1 {
		found = append(found, "R1 productDoor has another key than products")
	}
	names := map[string]bool{}
	for _, p := range list(door["products"]) {
		line, _ := p.(obj)
		name := str(line, "name")
		if len(line) != 3 || name == "" || str(line, "organization") == "" || str(line, "environment") == "" {
			found = append(found, fmt.Sprintf("R1 the line of product %q has not exactly name, organization and environment", name))
		}
		if names[name] {
			found = append(found, fmt.Sprintf("R1 product %q is listed twice", name))
		}
		names[name] = true
	}
	return found
}

// judge holds the rules R2 to R6. No Deployment with the rights is an error:
// then nothing says what is in force.
func judge(door obj, docs []obj) ([]string, error) {
	var found []string
	want := lines(door["products"])
	carried, accounts := 0, 0
	user := "system:serviceaccount:" + namespace + ":" + account
	for _, d := range docs {
		where := str(d, "kind") + " " + str(d, "metadata", "namespace") + "/" + str(d, "metadata", "name")
		switch str(d, "kind") {
		case "Deployment":
			for _, e := range settings(d) {
				value := str(e, "value")
				if str(e, "name") != rightsEnv {
					if strings.Contains(value, account) {
						found = append(found, fmt.Sprintf("R6 %s: the setting %s names the account of the door", where, str(e, "name")))
					}
					continue
				}
				carried++
				var got obj
				if err := json.Unmarshal([]byte(value), &got); err != nil {
					found = append(found, fmt.Sprintf("R2 %s: the rights in force do not parse: %v", where, err))
					continue
				}
				found = append(found, difference(where, want, lines(got["products"]))...)
				if len(got) != 1 {
					found = append(found, "R2 "+where+": the rights in force have another key than products")
				}
			}
		case "ServiceAccount":
			if str(d, "metadata", "name") == account {
				accounts++
				if ns := str(d, "metadata", "namespace"); ns != namespace {
					found = append(found, fmt.Sprintf("R3 %s: the account of the door lives in %s only", where, namespace))
				}
			}
		case "RoleBinding", "ClusterRoleBinding":
			for _, s := range list(d["subjects"]) {
				subject, _ := s.(obj)
				name := str(subject, "name")
				if name == account || name == user || name == "system:serviceaccounts:"+namespace {
					found = append(found, fmt.Sprintf("R4 %s gives the account of the door the rights of %s %s", where, str(d, "roleRef", "kind"), str(d, "roleRef", "name")))
				}
			}
		case "Secret":
			if str(d, "type") == "kubernetes.io/service-account-token" &&
				str(d, "metadata", "annotations", "kubernetes.io/service-account.name") == account {
				found = append(found, "R5 "+where+" holds a fixed token of the account of the door")
			}
		}
	}
	if carried == 0 {
		return nil, fmt.Errorf("no Deployment carries %s", rightsEnv)
	}
	if len(want) > 0 && accounts == 0 {
		found = append(found, "R3 products are listed and the ServiceAccount "+account+" does not exist")
	}
	if len(want) == 0 && accounts > 0 {
		found = append(found, "R3 no product is listed and the ServiceAccount "+account+" exists")
	}
	return found, nil
}

// difference names each line that stands on one side only.
func difference(where string, want, got []string) []string {
	if reflect.DeepEqual(want, got) {
		return nil
	}
	var found []string
	count := map[string]int{}
	for _, l := range want {
		count[l]++
	}
	for _, l := range got {
		count[l]--
	}
	for l, n := range count {
		if n > 0 {
			found = append(found, "R2 "+where+": in the file and not in force: "+l)
		}
		if n < 0 {
			found = append(found, "R2 "+where+": in force and not in the file: "+l)
		}
	}
	sort.Strings(found)
	return found
}

// lines returns each element of a list as JSON with sorted keys, sorted.
func lines(v any) []string {
	out := []string{}
	for _, e := range list(v) {
		b, _ := json.Marshal(e) // the value came from JSON
		out = append(out, string(b))
	}
	sort.Strings(out)
	return out
}

// settings returns every env entry of the containers of a Deployment.
func settings(d obj) []obj {
	var out []obj
	pod := at(d, "spec", "template", "spec")
	for _, kind := range []string{"containers", "initContainers"} {
		for _, c := range list(pod[kind]) {
			container, _ := c.(obj)
			for _, e := range list(container["env"]) {
				if env, ok := e.(obj); ok {
					out = append(out, env)
				}
			}
		}
	}
	return out
}

func list(v any) []any {
	l, _ := v.([]any)
	return l
}

func at(o obj, path ...string) obj {
	for _, p := range path {
		o, _ = o[p].(obj)
	}
	return o
}

func str(o obj, path ...string) string {
	s, _ := at(o, path[:len(path)-1]...)[path[len(path)-1]].(string)
	return s
}

// flatten puts the items of a List in its place.
func flatten(docs []obj) []obj {
	var out []obj
	for _, d := range docs {
		items, isList := d["items"].([]any)
		if !isList {
			out = append(out, d)
			continue
		}
		for _, i := range items {
			if o, ok := i.(obj); ok {
				out = append(out, o)
			}
		}
	}
	return out
}

// documents reads YAML or JSON through yq; an empty document is skipped.
func documents(text []byte) ([]obj, error) {
	b, err := tool(text, ".", "yq", "-p=yaml", "-o=json", "-I=0", ".", "-")
	if err != nil {
		return nil, err
	}
	var docs []obj
	sc := bufio.NewScanner(bytes.NewReader(b))
	sc.Buffer(make([]byte, 1<<20), 256<<20)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || line == "null" {
			continue
		}
		var o obj
		if err := json.Unmarshal([]byte(line), &o); err != nil {
			return nil, fmt.Errorf("a document is not an object: %w", err)
		}
		docs = append(docs, o)
	}
	return docs, sc.Err()
}

func say(w io.Writer, format string, args ...any) {
	_, _ = fmt.Fprintf(w, format, args...)
}

// tool runs a program in dir with stdin and returns its standard output.
func tool(stdin []byte, dir, name string, args ...string) ([]byte, error) {
	c := exec.Command(name, args...) // #nosec G204 -- the guard's own tools
	c.Dir = dir
	c.Stdin = bytes.NewReader(stdin)
	var stdout, stderr bytes.Buffer
	c.Stdout, c.Stderr = &stdout, &stderr
	if err := c.Run(); err != nil {
		return nil, fmt.Errorf("%s %s: %w: %s", name, strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
	}
	return stdout.Bytes(), nil
}
