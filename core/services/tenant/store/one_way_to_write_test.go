package store

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"strings"
	"testing"
)

// collectionWrites are the calls of the driver that change documents.
var collectionWrites = map[string]bool{
	"InsertOne": true, "InsertMany": true,
	"UpdateOne": true, "UpdateMany": true, "UpdateByID": true,
	"ReplaceOne": true, "DeleteOne": true, "DeleteMany": true,
	"FindOneAndUpdate": true, "FindOneAndReplace": true, "FindOneAndDelete": true,
	"BulkWrite": true,
}

// asksForTheHeld are the calls that refuse an Organization that is not held:
// holds itself, and change, whose claim asks it.
var asksForTheHeld = map[string]bool{"holds": true, "change": true}

// recordWrites change a record that is already there. Only the insert of a new
// one needs no claim: its id is unique.
var recordWrites = map[string]bool{
	"InsertMany": true,
	"UpdateOne":  true, "UpdateMany": true, "UpdateByID": true,
	"ReplaceOne": true, "DeleteOne": true, "DeleteMany": true,
	"FindOneAndUpdate": true, "FindOneAndReplace": true, "FindOneAndDelete": true,
	"BulkWrite": true,
}

// Every write of an Organization's records is a method of LockedOrganization
// that first asks whether it holds the Organization. A new write anywhere else
// in this package is one that overlaps with the others.
func TestOnlyAHeldOrganizationIsWritten(t *testing.T) {
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	held := 0
	for _, e := range entries {
		if !strings.HasSuffix(e.Name(), ".go") || strings.HasSuffix(e.Name(), "_test.go") {
			continue
		}
		file, err := parser.ParseFile(token.NewFileSet(), e.Name(), nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, d := range file.Decls {
			fn, ok := d.(*ast.FuncDecl)
			if !ok || fn.Body == nil || !calls(fn, collectionWrites) {
				continue
			}
			if receiver(fn) != "LockedOrganization" || !calls(fn, asksForTheHeld) {
				t.Errorf("%s: %s writes without asking for the held Organization", e.Name(), fn.Name.Name)
				continue
			}
			if writesTheRecord(fn) && !calls(fn, map[string]bool{"change": true}) {
				t.Errorf("%s: %s writes the Organization's record without a claim: another process does not wait for it",
					e.Name(), fn.Name.Name)
				continue
			}
			held++
		}
	}
	if held == 0 {
		t.Error("no write found: this test looks for the wrong calls")
	}
}

// collectionReads are the calls of the driver that read documents.
var collectionReads = map[string]bool{
	"Find": true, "FindOne": true, "CountDocuments": true, "EstimatedDocumentCount": true,
	"Aggregate": true, "Distinct": true, "Watch": true,
}

// Every read goes through reading.go, which tells a read that ended early from
// one that found nothing.
func TestOnlyReadingGoReads(t *testing.T) {
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	reads := 0
	for _, e := range entries {
		if !strings.HasSuffix(e.Name(), ".go") || strings.HasSuffix(e.Name(), "_test.go") {
			continue
		}
		file, err := parser.ParseFile(token.NewFileSet(), e.Name(), nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, d := range file.Decls {
			fn, ok := d.(*ast.FuncDecl)
			if !ok || fn.Body == nil || !readsTheDriver(fn) {
				continue
			}
			reads++
			if e.Name() != "reading.go" {
				t.Errorf("%s: %s reads from the driver itself: a read that ended early can look like an empty answer",
					e.Name(), fn.Name.Name)
			}
		}
	}
	if reads == 0 {
		t.Error("no read found: this test looks for the wrong calls")
	}
}

func receiver(fn *ast.FuncDecl) string {
	if fn.Recv == nil {
		return ""
	}
	star, ok := fn.Recv.List[0].Type.(*ast.StarExpr)
	if !ok {
		return ""
	}
	name, ok := star.X.(*ast.Ident)
	if !ok {
		return ""
	}
	return name.Name
}

func calls(fn *ast.FuncDecl, names map[string]bool) bool {
	found := false
	ast.Inspect(fn.Body, func(n ast.Node) bool {
		if sel, ok := n.(*ast.SelectorExpr); ok && names[sel.Sel.Name] {
			found = true
		}
		return !found
	})
	return found
}

// readsTheDriver finds a read of documents; options.Find() only builds options.
func readsTheDriver(fn *ast.FuncDecl) bool {
	found := false
	ast.Inspect(fn.Body, func(n ast.Node) bool {
		if sel, ok := n.(*ast.SelectorExpr); ok && collectionReads[sel.Sel.Name] {
			if of, ok := sel.X.(*ast.Ident); !ok || of.Name != "options" {
				found = true
			}
		}
		return !found
	})
	return found
}

// writesTheRecord finds tenants().<a write of a record that is there>.
func writesTheRecord(fn *ast.FuncDecl) bool {
	found := false
	ast.Inspect(fn.Body, func(n ast.Node) bool {
		sel, ok := n.(*ast.SelectorExpr)
		if !ok || !recordWrites[sel.Sel.Name] {
			return !found
		}
		of, ok := sel.X.(*ast.CallExpr)
		if !ok {
			return !found
		}
		if on, ok := of.Fun.(*ast.SelectorExpr); ok && on.Sel.Name == "tenants" {
			found = true
		}
		return !found
	})
	return found
}
