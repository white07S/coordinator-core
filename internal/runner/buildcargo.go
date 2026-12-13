package runner

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"io"
	"io/fs"
	"maps"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"

	"github.com/BurntSushi/toml"
)

func cargoHome() (string, error) {
	if home := os.Getenv("CARGO_HOME"); home != "" {
		return filepath.Abs(home)
	}
	user, err := os.UserHomeDir()
	return filepath.Join(user, ".cargo"), err
}

// A lock source can carry only Cargo's Git reference and a commit ID.
// Return just the host even when refusing a URL with user information.
func cargoGitHost(raw string) (string, bool) {
	u, err := url.Parse(raw)
	if err != nil {
		return "", false
	}
	host := u.Hostname()
	if host == "" && u.Scheme == "file" {
		host = "local file"
	}
	query, err := url.ParseQuery(u.RawQuery)
	if err != nil || host == "" || u.User != nil || !shaLike.MatchString(u.Fragment) {
		return host, false
	}
	for key := range query {
		if key != "tag" && key != "rev" && key != "branch" {
			return host, false
		}
	}
	return host, true
}

// Ask Cargo which workspace owns the package of the command, which starts in
// the tree's folder. Arguments after -- belong to the program or test harness
// and cannot select a different workspace.
func cargoWorkspace(ctx context.Context, tree *os.Root, folder string, args []string) (string, string) {
	manifest := ""
	flags := flag.NewFlagSet("cargo", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	flags.StringVar(&manifest, "manifest-path", manifest, "")
	flags.StringVar(&manifest, "m", manifest, "")
	for i, arg := range args {
		if arg == "--" {
			break
		}
		end := i + 1
		switch {
		case arg == "--manifest-path", arg == "-m":
			end = min(end+1, len(args))
		case strings.HasPrefix(arg, "--manifest-path="), strings.HasPrefix(arg, "-m="):
		default:
			continue
		}
		if flags.NFlag() != 0 || flags.Parse(args[i:end]) != nil {
			return "", "unsupported command"
		}
	}
	// from is the manifest named, or the nearest one to look for, from the root.
	given := flags.NFlag() != 0
	from := filepath.Join(folder, "Cargo.toml")
	locate := []string{"locate-project", "--workspace", "--frozen"}
	if given {
		if filepath.IsAbs(manifest) || strings.ContainsAny(manifest, ":\r\n") || filepath.Base(manifest) != "Cargo.toml" {
			return "", "unsupported command"
		}
		from = filepath.Join(folder, manifest)
		locate = append(locate, "--manifest-path", filepath.Clean(manifest))
	}
	if !filepath.IsLocal(from) {
		return "", "unsupported command"
	}
	if from == "Cargo.toml" {
		return from, ""
	}
	if given {
		info, err := buildFile(tree, from)
		if err != nil || !info.Mode().IsRegular() {
			return "", "unsupported command"
		}
	}
	cmd := exec.CommandContext(ctx, "cargo", locate...)
	cmd.Dir = filepath.Join(tree.Name(), folder)
	data, err := cmd.Output()
	var result struct{ Root string }
	if err != nil || json.Unmarshal(data, &result) != nil {
		return "", cargoReason(from, "workspace lookup failed")
	}
	root, err := filepath.Rel(tree.Name(), result.Root)
	if err != nil || !filepath.IsLocal(root) || filepath.Base(root) != "Cargo.toml" {
		return "", cargoReason(from, "workspace lookup failed")
	}
	return root, ""
}

// Never include Cargo diagnostics or source URLs. Quote unusual paths so
// the suggested command remains a single shell command.
func cargoReason(manifest, failure string) string {
	if strings.ContainsAny(manifest, ":\r\n") {
		return "secret: a file name"
	}
	if strings.HasPrefix(manifest, "-") {
		manifest = "./" + manifest
	}
	for _, part := range strings.Split(manifest, "/") {
		if !jobName.MatchString(part) {
			manifest = shellQuote(manifest)
			break
		}
	}
	return "cargo: " + failure + " for " + manifest + ". Run cargo fetch --locked --manifest-path " + manifest
}

func cargoLockSources(worktree, tree *os.Root, path string, staged bool) (map[string]string, string) {
	root := tree
	if !staged {
		root = worktree
	}
	info, err := buildFile(root, path)
	if !staged && errors.Is(err, fs.ErrNotExist) {
		return nil, ""
	}
	if err != nil || !info.Mode().IsRegular() {
		return nil, "unreadable lock file"
	}
	var lock struct {
		Package []struct{ Source string }
	}
	data, err := root.ReadFile(path)
	if err != nil || toml.Unmarshal(data, &lock) != nil {
		return nil, "unreadable lock file"
	}
	sources := map[string]string{}
	for _, pkg := range lock.Package {
		raw, ok := strings.CutPrefix(pkg.Source, "git+")
		if !ok {
			continue
		}
		host, safe := cargoGitHost(raw)
		if !safe {
			return nil, strings.TrimSpace("unsafe git source " + host)
		}
		if !staged {
			return nil, "ignored lock for git source " + host
		}
		sources[pkg.Source] = host
	}
	return sources, ""
}

func stageCargo(ctx context.Context, worktree, tree *os.Root, locks map[string]bool, q BuildRequest) string {
	if q.Args[0] == "go" || len(locks) == 0 {
		return ""
	}
	// A just recipe can enter any workspace. Only a direct Cargo command
	// tells us which lock to inspect.
	if q.Args[0] == "cargo" {
		manifest, why := cargoWorkspace(ctx, tree, q.Dir, q.Args[1:])
		if why != "" {
			return why
		}
		path := filepath.Join(filepath.Dir(manifest), "Cargo.lock")
		locks = map[string]bool{path: locks[path]}
	}
	var manifests []string
	checked := map[string]bool{}
	packages := map[string]bool{}
	home, err := cargoHome()
	for _, path := range slices.Sorted(maps.Keys(locks)) {
		manifest := filepath.Join(filepath.Dir(path), "Cargo.toml")
		sources, why := cargoLockSources(worktree, tree, path, locks[path])
		if why != "" {
			return cargoReason(manifest, why)
		}
		if len(sources) == 0 {
			continue
		}
		if err != nil {
			return cargoReason(manifest, "Cargo home lookup failed")
		}
		manifests = append(manifests, manifest)
		// Ask Cargo for the exact checkouts, including optional dependencies.
		// Never guess its URL hashes or its rules for deduplicating sources.
		cmd := exec.CommandContext(ctx, "cargo", "metadata", "--frozen", "--all-features", "--format-version=1", "--manifest-path", manifest)
		cmd.Dir = tree.Name()
		data, err := cmd.Output()
		var result struct {
			Packages []struct {
				Name, Version, Source string
				Manifest              string `json:"manifest_path"`
			}
		}
		if err != nil || json.Unmarshal(data, &result) != nil {
			hosts := slices.Compact(slices.Sorted(maps.Values(sources)))
			return cargoReason(manifest, "metadata failed with git sources from "+strings.Join(hosts, ", "))
		}
		for _, pkg := range result.Packages {
			if !strings.HasPrefix(pkg.Source, "git+") {
				continue
			}
			host, ok := sources[pkg.Source]
			if !ok {
				return cargoReason(manifest, "unexpected git source in metadata")
			}
			if !checked[pkg.Source] && !safeCargoCheckout(ctx, home, pkg.Manifest) {
				return cargoReason(manifest, "unsafe git source "+host)
			}
			checked[pkg.Source] = true
			packages[pkg.Name+"-"+pkg.Version] = true
		}
		for source, host := range sources {
			if !checked[source] {
				return cargoReason(manifest, "metadata missing git source "+host)
			}
		}
	}
	if len(manifests) == 0 {
		return ""
	}
	if !vendorCargo(ctx, tree, manifests, q.Out, packages) {
		// A single vendor invocation covers every --sync manifest. Cargo
		// identifies the failing one only in its unredacted diagnostics.
		var reasons []string
		for _, manifest := range manifests {
			reasons = append(reasons, cargoReason(manifest, "vendor failed"))
		}
		return strings.Join(reasons, ". ")
	}
	return verifyCargo(ctx, tree, q.Dir, manifests, home)
}

// Only accept the local settings Cargo creates. Git reads the files, with
// includes disabled so an include itself is rejected along with helpers,
// URL rewrites, extra headers and other unexpected settings.
func safeCargoCheckout(ctx context.Context, home, manifest string) bool {
	base := filepath.Join(home, "git", "checkouts")
	rel, err := filepath.Rel(base, manifest)
	if err != nil || !filepath.IsLocal(rel) {
		return false
	}
	parts := strings.Split(rel, string(filepath.Separator))
	if len(parts) < 3 {
		return false
	}
	db := filepath.Join(home, "git", "db", parts[0])
	checkout := filepath.Join(base, parts[0], parts[1])
	origin := (&url.URL{Scheme: "file", Path: db}).String()
	for _, path := range []string{filepath.Join(db, "config"), filepath.Join(checkout, ".git", "config")} {
		data, err := ExecStdout(ctx, nil, "git", "config", "--file", path, "--no-includes", "--null", "--list")
		if err != nil || len(data) == 0 {
			return false
		}
		for _, entry := range strings.Split(strings.TrimSuffix(string(data), "\x00"), "\x00") {
			switch entry {
			case "core.bare\ntrue", "core.bare\nfalse", "core.repositoryformatversion\n0", "core.filemode\ntrue",
				"core.logallrefupdates\ntrue", "core.autocrlf\nfalse", "remote.origin.url\n" + origin,
				"remote.origin.fetch\n+refs/heads/*:refs/remotes/origin/*",
				"branch.main.remote\norigin", "branch.main.merge\nrefs/heads/main",
				"branch.master.remote\norigin", "branch.master.merge\nrefs/heads/master":
			default:
				return false
			}
		}
	}
	// Cargo vendor dereferences links, which could copy data from
	// outside the checkout under an innocuous name.
	return filepath.WalkDir(checkout, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.Type()&fs.ModeSymlink != 0 {
			return fs.ErrInvalid
		}
		if path == filepath.Join(checkout, ".git") {
			return filepath.SkipDir
		}
		if entry.Name() == ".git" {
			return fs.ErrInvalid
		}
		return nil
	}) == nil
}

// Cargo generates both the package contents and the matching source
// replacements. Keep them together in the snapshot, never the worktree.
func vendorCargo(ctx context.Context, tree *os.Root, manifests, out []string, packages map[string]bool) bool {
	const sources = ".cargo/build-sources"
	if err := tree.Mkdir(".cargo", 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
		return false
	}
	if _, err := buildFile(tree, sources); !errors.Is(err, fs.ErrNotExist) {
		return false
	}
	config := ".cargo/config.toml"
	if _, err := tree.Lstat(".cargo/config"); !errors.Is(err, fs.ErrNotExist) {
		config = ".cargo/config"
	}
	if info, err := tree.Lstat(config); !errors.Is(err, fs.ErrNotExist) && (err != nil || !info.Mode().IsRegular()) {
		return false
	}
	for _, path := range out {
		path = filepath.Clean(path)
		if path == config || strings.HasPrefix(path, sources+"/") {
			return false
		}
	}
	// Vendor outside the tree. Registry crates already travel in the
	// shared cache, so move only the Git packages into the job.
	dir := filepath.Dir(tree.Name())
	args := []string{"vendor", "--frozen", "--versioned-dirs", "--manifest-path", manifests[0]}
	for _, manifest := range manifests[1:] {
		args = append(args, "--sync", manifest)
	}
	destination := filepath.Join("..", sources)
	cmd := exec.CommandContext(ctx, "cargo", append(args, destination)...)
	cmd.Dir = tree.Name()
	data, err := cmd.Output()
	var replacement struct {
		Source map[string]map[string]string `toml:"source"`
	}
	if err != nil || toml.Unmarshal(data, &replacement) != nil || replacement.Source["vendored-sources"]["directory"] != destination {
		return false
	}
	replacement.Source["vendored-sources"]["directory"] = sources
	delete(replacement.Source, "crates-io")
	if tree.Mkdir(sources, 0o700) != nil {
		return false
	}
	for name := range packages {
		path := filepath.Join(sources, name)
		if filepath.Base(name) != name || os.Rename(filepath.Join(dir, path), filepath.Join(tree.Name(), path)) != nil {
			return false
		}
		// Git packages have no package checksum. Omit the per-file hashes
		// that can look like credentials next to their file names.
		checksum := filepath.Join(path, ".cargo-checksum.json")
		if tree.Remove(checksum) != nil || tree.WriteFile(checksum, []byte(`{"files":{},"package":null}`), 0o600) != nil {
			return false
		}
	}
	f, err := tree.OpenFile(config, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return false
	}
	if _, err = f.WriteString("\n"); err == nil {
		err = toml.NewEncoder(f).Encode(replacement)
	}
	return f.Close() == nil && err == nil
}

// Prove the snapshot resolves with only the registry before SSH. Cargo reads
// its configuration from the folder it starts in, so start where the command will.
func verifyCargo(ctx context.Context, tree *os.Root, folder string, manifests []string, home string) string {
	clean := filepath.Join(filepath.Dir(tree.Name()), "cargo-home")
	if os.Mkdir(clean, 0o700) != nil || os.Symlink(filepath.Join(home, "registry"), filepath.Join(clean, "registry")) != nil {
		return cargoReason(manifests[0], "offline check setup failed")
	}
	for _, manifest := range manifests {
		cmd := exec.CommandContext(ctx, "cargo", "fetch", "--frozen", "--manifest-path", filepath.Join(tree.Name(), manifest))
		cmd.Dir = filepath.Join(tree.Name(), folder)
		cmd.Env = append(os.Environ(), "CARGO_HOME="+clean)
		if cmd.Run() != nil {
			return cargoReason(manifest, "offline check failed")
		}
	}
	return ""
}
