// Command sandbox is the v8go-embedded shader runtime, spawned by the
// orchestrator via os/exec and driven over stdin/stdout using the §7 binary
// frame codec. It is a separate binary so the orchestrator never links V8.
package main

import (
	"flag"
	"fmt"
	"io"
	"os"

	"arclamp/internal/sandbox"
)

func main() {
	check := flag.Bool("check", false, "compile the source read from stdin, exit 0/1")
	flag.Parse()

	if *check {
		src, err := io.ReadAll(os.Stdin)
		if err != nil {
			fmt.Fprintln(os.Stderr, "read:", err)
			os.Exit(2)
		}
		if err := sandbox.Check(string(src)); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		os.Exit(0)
	}

	r, err := sandbox.New(os.Stdin, os.Stdout)
	if err != nil {
		fmt.Fprintln(os.Stderr, "init:", err)
		os.Exit(2)
	}
	if err := r.Run(); err != nil {
		fmt.Fprintln(os.Stderr, "run:", err)
		os.Exit(2)
	}
}
