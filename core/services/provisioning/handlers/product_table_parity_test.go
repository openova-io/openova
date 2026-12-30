package handlers

import (
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"sort"
	"strconv"
	"testing"
)

// cartProductsSource is catalyst-api's product table, the other side of
// applicationOfProduct: this service names a catalogue id on the day-2 route,
// catalyst-api resolves it to the Application with cartProducts. The test reads
// the file from the repository (the workflow's paths include it).
var cartProductsSource = filepath.Join("..", "..", "..", "..",
	"products", "catalyst", "bootstrap", "api", "internal", "orgintake", "initial_applications.go")

// TestProductTables_AgreeWithCatalystAPI fails when the two services' product
// tables differ: every product with an Application in catalyst-api's
// cartProducts is in applicationOfProduct with the same Application, and no
// other. A product one side installs and the other does not would be waited
// for, or refused, by the side that does not know it.
func TestProductTables_AgreeWithCatalystAPI(t *testing.T) {
	theirs := readCartProducts(t, cartProductsSource)
	if len(theirs) == 0 {
		t.Fatalf("%s: cartProducts has no product with an Application; the table was not read", cartProductsSource)
	}
	// A retiring product (retiredProducts) keeps its Application in both
	// tables so that its uninstall still finds what to remove (AIP-181).
	for product, app := range theirs {
		if ours, ok := applicationOf(product); !ok || ours != app {
			t.Errorf("product %q: catalyst-api names %q, applicationOfProduct and retiredProducts have %q (known %v)", product, app, ours, ok)
		}
	}
	for _, table := range []map[string]string{applicationOfProduct, retiredProducts} {
		for product, app := range table {
			if _, ok := theirs[product]; !ok {
				t.Errorf("product %q: this service names %q, catalyst-api's cartProducts has no Application for it", product, app)
			}
		}
	}
	for product := range retiredProducts {
		if _, both := applicationOfProduct[product]; both {
			t.Errorf("product %q is retiring and installable at once", product)
		}
	}
	if t.Failed() {
		t.Logf("catalyst-api's products with an Application: %v", sortedKeys(theirs))
	}
}

// productsWithoutApplication are the storefront's products that install no
// Application on this Sovereign: catalyst-api lists each with "" and this
// service installs nothing for them. A product missing from cartProducts is
// not a product of the catalogue at all, which is not the same answer.
var productsWithoutApplication = []string{
	"bookstack", "cal-com", "chatwoot", "formbricks", "ghost", "gitea", "invoiceshelf", "listmonk",
	"mysql", "nextcloud", "nocodb", "postgres", "redis", "rocket-chat", "umami",
	"uptime-kuma", "vaultwarden",
}

// TestProductTables_ProductsWithoutApplication fails when catalyst-api's
// table drops a product it lists with "", gives one an Application this
// service does not know, or lists with "" a product not named here.
func TestProductTables_ProductsWithoutApplication(t *testing.T) {
	all := readAllCartProducts(t, cartProductsSource)
	none := map[string]bool{}
	for _, product := range productsWithoutApplication {
		none[product] = true
		if app, ok := all[product]; !ok || app != "" {
			t.Errorf("product %q: catalyst-api's cartProducts has %q (listed %v), want it listed with \"\"", product, app, ok)
		}
		if _, ok := applicationOfProduct[product]; ok {
			t.Errorf("product %q: applicationOfProduct installs it, yet it has no Application", product)
		}
	}
	for product, app := range all {
		if app == "" && !none[product] {
			t.Errorf("product %q: catalyst-api lists it with \"\", productsWithoutApplication does not name it", product)
		}
	}
}

// readCartProducts parses the Go file path and returns the entries of the map
// literal var cartProducts whose Application is not "".
func readCartProducts(t *testing.T, path string) map[string]string {
	t.Helper()
	out := map[string]string{}
	for product, app := range readAllCartProducts(t, path) {
		if app != "" {
			out[product] = app
		}
	}
	return out
}

// readAllCartProducts parses the Go file path and returns every entry of the
// map literal var cartProducts, "" included.
func readAllCartProducts(t *testing.T, path string) map[string]string {
	t.Helper()
	file, err := parser.ParseFile(token.NewFileSet(), path, nil, 0)
	if err != nil {
		t.Fatalf("read catalyst-api's product table: %v", err)
	}
	var lit *ast.CompositeLit
	ast.Inspect(file, func(n ast.Node) bool {
		spec, ok := n.(*ast.ValueSpec)
		if !ok || len(spec.Names) != 1 || spec.Names[0].Name != "cartProducts" || len(spec.Values) != 1 {
			return true
		}
		lit, _ = spec.Values[0].(*ast.CompositeLit)
		return false
	})
	if lit == nil {
		t.Fatalf("%s: no map literal var cartProducts", path)
	}
	out := map[string]string{}
	for _, elt := range lit.Elts {
		kv, ok := elt.(*ast.KeyValueExpr)
		if !ok {
			t.Fatalf("%s: cartProducts entry %T is not key: value", path, elt)
		}
		out[stringLit(t, path, kv.Key)] = stringLit(t, path, kv.Value)
	}
	return out
}

func stringLit(t *testing.T, path string, e ast.Expr) string {
	t.Helper()
	lit, ok := e.(*ast.BasicLit)
	if !ok || lit.Kind != token.STRING {
		t.Fatalf("%s: cartProducts holds %T, not a string literal", path, e)
	}
	s, err := strconv.Unquote(lit.Value)
	if err != nil {
		t.Fatalf("%s: %v", path, err)
	}
	return s
}

func sortedKeys(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
