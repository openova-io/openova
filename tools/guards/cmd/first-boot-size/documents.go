package main

// The first-boot documents of a pack whose user data only names an object
// (infra/providers/aws/first-boot.tf). No cloud-init reads such a document: the
// strict parser of the first-boot program does (core/cmd/sovereign-ops/internal/
// firstboot/document.go), so a directive the template gains and the parser does
// not know stops a first boot. The mode documents renders the document of every
// control plane in every layout the pack lists, from the pack's own expressions
// and the shared template, and the program's test real_document_test.go feeds
// each to that parser.

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// packDocuments is the documents of a pack: a local of its main.tf that is a
// map of documents by region code, its inputs over the worst case's, and the
// layouts it is rendered for.
type packDocuments struct {
	Local   string           `json:"local"`
	With    map[string]any   `json:"with"`
	Layouts []documentLayout `json:"layouts"`
}

// documentLayout is the first Regions regions of the worst case, each with the
// values of Region over its own, rendered with the inputs of With over the
// documents' own.
type documentLayout struct {
	Label   string         `json:"label"`
	Regions int            `json:"regions"`
	Region  map[string]any `json:"region"`
	With    map[string]any `json:"with"`
}

// document is one rendered document.
type document struct {
	layout, region, text string
}

// renderDocuments renders the document of every region in every layout.
func renderDocuments(root, pack string, wc packWorstCase, tofu tofuRunner) ([]document, error) {
	if wc.Documents == nil || wc.Documents.Local == "" || len(wc.Documents.Layouts) == 0 {
		return nil, fmt.Errorf("%s/%s/%s lists no documents", providersDir, pack, worstCaseJSON)
	}
	var out []document
	for _, l := range wc.Documents.Layouts {
		if l.Label == "" || l.Regions < 1 || l.Regions > len(wc.Regions) {
			return nil, fmt.Errorf("the documents layout %q of %s has %d regions; the worst case states %d", l.Label, pack, l.Regions, len(wc.Regions))
		}
		one := wc
		one.RegionCounts = []int{l.Regions}
		one.Regions, one.Surfaces = nil, nil
		with := maps.Clone(wc.Documents.With)
		if with == nil {
			with = map[string]any{}
		}
		maps.Copy(with, l.With)
		for _, r := range wc.Regions[:l.Regions] {
			r = maps.Clone(r)
			maps.Copy(r, l.Region)
			one.Regions = append(one.Regions, r)
			one.Surfaces = append(one.Surfaces, packSurface{Local: wc.Documents.Local, Key: r["code"], Label: fmt.Sprint(r["code"]), With: with})
		}
		surfaces, err := renderPack(root, pack, one, tofu)
		if err != nil {
			return nil, fmt.Errorf("the documents layout %q: %w", l.Label, err)
		}
		// renderPack gives each surface twice, for the first and the last
		// region; the key of these is a region's own, so the two are one text.
		if len(surfaces) != 2*l.Regions {
			return nil, fmt.Errorf("the documents layout %q: %d renders of %d regions", l.Label, len(surfaces), l.Regions)
		}
		for i, r := range one.Regions {
			out = append(out, document{layout: l.Label, region: fmt.Sprint(r["code"]), text: surfaces[2*i].text})
		}
	}
	return out, nil
}

func runDocuments(args []string, out, errw io.Writer) int {
	return documentsWith(args, out, errw, execTofu)
}

// documentsWith writes each document to the folder, byte for byte what the
// pack stores, and prints "<layout> TAB <region code> TAB <file name>" for it.
func documentsWith(args []string, out, errw io.Writer, tofu tofuRunner) int {
	flags := flag.NewFlagSet("first-boot-size documents", flag.ContinueOnError)
	flags.SetOutput(errw)
	rootFlag := flags.String("root", "", "the repository root (default: the top of the Git tree of the working folder)")
	provider := flags.String("provider", "", "the pack whose documents are listed in "+providersDir+"/<pack>/"+worstCaseJSON)
	dir := flags.String("dir", "", "the folder the documents are written to")
	if err := flags.Parse(args); err != nil {
		return 2
	}
	root, ok := repoRoot(*rootFlag, errw)
	if !ok {
		return 2
	}
	if err := writeDocuments(root, *provider, *dir, out, tofu); err != nil {
		say(errw, "first-boot-size: %v\n", err)
		return 2
	}
	return 0
}

func writeDocuments(root, provider, dir string, out io.Writer, tofu tofuRunner) error {
	packs, err := dataPacks(root)
	if err != nil {
		return err
	}
	if !slices.Contains(packs, provider) || dir == "" {
		return errors.New("documents needs -dir and -provider, one of " + strings.Join(packs, ", "))
	}
	text, err := os.ReadFile(filepath.Clean(filepath.Join(root, providersDir, provider, worstCaseJSON)))
	if err != nil {
		return err
	}
	wc, err := decodePack(text)
	if err != nil {
		return fmt.Errorf("%s/%s/%s: %w", providersDir, provider, worstCaseJSON, err)
	}
	docs, err := renderDocuments(root, provider, wc, tofu)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return err
	}
	for _, d := range docs {
		name := renderName(provider, d.layout+" "+d.region)
		if err := os.WriteFile(filepath.Join(dir, name), []byte(d.text), 0o600); err != nil {
			return err
		}
		say(out, "%s\t%s\t%s\n", d.layout, d.region, name)
	}
	return nil
}
