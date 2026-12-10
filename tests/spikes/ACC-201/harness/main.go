// Command harness drives scripted SSH sessions through guacd and analyses the recordings
// for the ACC-201 spike (typed-line reconstruction, typescript extraction, redaction,
// rule precision and recall).
package main

import (
	"fmt"
	"os"
)

func main() {
	if len(os.Args) < 3 {
		fmt.Fprintln(os.Stderr, "usage: harness drive|stress|analyze <root>")
		os.Exit(2)
	}
	root := os.Args[2]
	var err error
	switch os.Args[1] {
	case "drive":
		err = drive(root, false)
	case "stress":
		err = drive(root, true)
	case "analyze":
		err = analyze(root)
	default:
		err = fmt.Errorf("unknown command %q", os.Args[1])
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}
