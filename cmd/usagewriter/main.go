// Command usagewriter reads one Claude Code status line redraw from standard input.
package main

import (
	"flag"
	"io"
	"log"
	"os"

	"github.com/white07S/coordinator-core/internal/usage"
)

func main() {
	dir := flag.String("dir", "", "existing usage directory")
	flag.Parse()
	if *dir == "" || flag.NArg() != 0 {
		log.Fatal("usage: usagewriter -dir <usage directory>")
	}
	input, err := io.ReadAll(os.Stdin)
	if err != nil {
		log.Fatal(err)
	}
	if err := (usage.Dir{Path: *dir}).WriteStatusLine(input); err != nil {
		log.Fatal(err)
	}
}
