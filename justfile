# coordinator-core. `just` lists the recipes.

set dotenv-load := true

_default:
    @just --list

# Once per clone: the commit-msg hook (scripts/leakscan.py) for this repository.
setup:
    git config core.hooksPath .githooks
    @echo "commit-msg hook installed (.githooks)"

# Format, vet, and the tests with the race detector. The database tests need TEST_DATABASE_URL* (CONTRIBUTING.md); without them they are skipped.
check:
    test -z "$(gofmt -l .)"
    go vet ./...
    go test -race ./...
    python3 -B -m unittest discover -s scripts -p 'test_*.py'

# No build output or very large file is tracked, after the check's own tests (as CI runs them).
tracked-files:
    python3 -B -m unittest discover -s scripts -p test_check_tracked_files.py
    python3 -B scripts/check_tracked_files.py

# The tests only.
test:
    go test -race ./...

# Build the status page into web/dist, which the program embeds; commit web/dist with the change.
web:
    cd web && npm ci --ignore-scripts && npm run build

# The committed web/dist is its sources' build (as CI checks it).
web-check: web
    git diff --exit-code --stat -- web/dist
    test -z "$(git status --porcelain -- web/dist)"

# The program, in bin/.
build:
    CGO_ENABLED=0 go build -trimpath -o bin/coordinator ./cmd/coordinator

# Apply the database migrations as the database's owner, from the URL in the named variable.
migrate env="DATABASE_OWNER_URL":
    go run ./cmd/migrate {{env}}
