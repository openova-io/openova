// Command model-images holds the model images of the model plane: the weights
// that the bootstrap kit's embedding, reranking and transcription servers load,
// each as an image of ours, so that a Sovereign takes them from its own registry
// and never from the public model hub.
//
// models.json lists each model with its repository at the hub, the revision, the
// files the server reads (size and SHA-256 each) and the digest of the image that
// follows from them. An image has one layer over nothing: the files in /model and
// a statically linked /bin/cp, busybox's, taken out of one layer of the public
// busybox image by digest (copyProgram). It has no time stamp and the layer is
// not compressed, so the digest follows from models.json alone: whoever packs it
// gets the same image, and a file that changed at the hub is refused.
//
// Subcommands (from tools/guards):
//
//	go run ./cmd/model-images list
//	    prints one line per model: name, image, tag and digest.
//	go run ./cmd/model-images pack -out DIR NAME
//	    fetches the model's files and the copy program, anonymously, writes the
//	    image as an OCI image layout to DIR and prints its digest. Exit 1 when a
//	    file is not the listed one or the digest differs from the listed one.
//
// A new model or revision: write its entry, run pack, put the digest it prints
// into the entry and into the kit's slot, and push. The workflow
// mirror-model-images publishes and signs the image when the change is on main.
//
// The rules are in main_test.go, which tree-guards runs on every pull request:
//
//	M1  every entry of models.json is complete and listed once;
//	M2  no file of clusters/_template/bootstrap-kit names a model of the hub,
//	    hf://, outside a comment;
//	M3  such a file names a model image only as models.json holds it, with that
//	    digest, and models.json holds no image that no file of the kit names.
//
// They are not a subcommand: the workflow would then read the whole kit, and
// each change of the kit would fetch every model again. A test shows that each
// rule can fail.
package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"
)

func say(w io.Writer, format string, args ...any) {
	_, _ = fmt.Fprintf(w, format, args...)
}

const usage = "usage: model-images list | pack -out DIR NAME (see the comment of main.go)\n"

func run(ctx context.Context, args []string, src source, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		say(stderr, usage)
		return 2
	}
	l, err := parseList(listJSON)
	if err != nil {
		say(stderr, "model-images: models.json: %v\n", err)
		return 2
	}
	if bad := wellFormed(l); len(bad) > 0 {
		say(stderr, "model-images: %s\n", bad[0])
		return 2
	}
	fs := flag.NewFlagSet("model-images "+args[0], flag.ContinueOnError)
	fs.SetOutput(stderr)
	switch args[0] {
	case "list":
		if fs.Parse(args[1:]) != nil || fs.NArg() != 0 {
			return 2
		}
		for _, m := range l.Models {
			say(stdout, "%s %s %s %s\n", m.Name, m.image(), m.tag(), m.Digest)
		}
		return 0
	case "pack":
		out := fs.String("out", "", "the layout folder to write (empty or absent)")
		if fs.Parse(args[1:]) != nil || *out == "" || fs.NArg() != 1 {
			say(stderr, usage)
			return 2
		}
		m, ok := l.model(fs.Arg(0))
		if !ok {
			say(stderr, "model-images: models.json lists no model %q\n", fs.Arg(0))
			return 2
		}
		digest, err := pack(ctx, src, l.CopyProgram, m, *out)
		if err != nil {
			say(stderr, "model-images: %s: %v\n", m.Name, err)
			return 1
		}
		say(stdout, "%s\n", digest)
		if digest != m.Digest {
			say(stderr, "model-images: %s: the files give the digest %s; models.json lists %s\n", m.Name, digest, m.Digest)
			return 1
		}
		return 0
	}
	say(stderr, usage)
	return 2
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	code := run(ctx, os.Args[1:], publicSource(), os.Stdout, os.Stderr)
	stop()
	os.Exit(code)
}
