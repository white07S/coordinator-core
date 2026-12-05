// Command agenttoken makes an MCP token for an agent (creating it, or replacing its token) and
// prints the token once. Only the token's hash is stored, in the database and schema of the
// configuration file (the server's: -config, default config/coordinator.json).
// Usage: agenttoken [-config file] <agent> <provider> [enable]; "enable" also re-enables a
// disabled agent.
package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"os"

	"github.com/white07S/coordinator-core/config"
	"github.com/white07S/coordinator-core/internal/mcpserver"
	"github.com/white07S/coordinator-core/internal/store"
)

func main() {
	path := flag.String("config", "config/coordinator.json", "the server's configuration file")
	flag.Parse()
	args := flag.Args()
	if len(args) < 2 || len(args) > 3 || (len(args) == 3 && args[2] != "enable") {
		log.Fatal("usage: agenttoken [-config file] <agent> <claude|codex|other> [enable]")
	}
	cfg, err := config.Load(*path)
	if err != nil {
		log.Fatal(err)
	}
	url, err := cfg.DatabaseURL()
	if err != nil {
		log.Fatal(err)
	}
	ctx := context.Background()
	s, err := store.Open(ctx, url)
	if err != nil {
		log.Fatal(err)
	}
	defer s.Close()
	token, err := mcpserver.IssueToken(ctx, s.WithSession(cfg.Session()), args[0], args[1], len(args) == 3)
	if err != nil {
		log.Fatal(err)
	}
	fmt.Fprintf(os.Stderr, "token for %s in %s (shown once; only its hash is kept; a new one replaces it):\n", args[0], *path)
	fmt.Println(token)
}
