// Command migrate brings the coordinator's database up to the schema this build expects.
// It connects as the database's owner role, through the URL in the environment variable named
// by its first argument (default DATABASE_URL_MIGRATIONS), into the schema named by its second
// (default public; a live server and the test suite never share one).
package main

import (
	"context"
	"fmt"
	"log"
	"os"

	"github.com/white07S/coordinator-core/internal/store"
)

func main() {
	env := "DATABASE_URL_MIGRATIONS"
	if len(os.Args) > 1 {
		env = os.Args[1]
	}
	url := os.Getenv(env)
	if url == "" {
		log.Fatalf("migrate: %s is not set (just loads it from .env)", env)
	}
	ctx := context.Background()
	s, err := store.Open(ctx, url)
	if err != nil {
		log.Fatal(err)
	}
	if len(os.Args) > 2 {
		s = s.WithSession(store.Session{Schema: os.Args[2]})
	}
	defer s.Close()
	applied, err := s.Migrate(ctx)
	if err != nil {
		log.Fatal(err)
	}
	fmt.Printf("migrate: applied %v; schema at version %d\n", applied, store.LatestVersion())
}
