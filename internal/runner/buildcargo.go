package runner

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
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

// Read the staged locks even for a just recipe or a nested workspace. Cargo
// diagnostics can contain the whole URL. Only report the parsed hostname.
func stageCargo(ctx context.Context, worktree, tree *os.Root, locks map[string]bool, q BuildRequest) string {
	var manifests []string
	sources := map[string]string{}
	var hosts []string
	for path, staged := range locks {
		root := tree
		if !staged {
			root = worktree
		}
		info, err := buildFile(root, path)
		if !staged && errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil || !info.Mode().IsRegular() {
			return "cargo: unreadable lock file"
		}
		var lock struct {
			Package []struct{ Source string }
		}
		data, err := root.ReadFile(path)
		if err != nil || toml.Unmarshal(data, &lock) != nil {
			return "cargo: unreadable lock file"
		}
		hasGit := false
		for _, pkg := range lock.Package {
			raw, ok := strings.CutPrefix(pkg.Source, "git+")
			if !ok {
				continue
			}
			host, safe := cargoGitHost(raw)
			if !safe {
				return strings.TrimSpace("cargo: unsafe git source " + host)
			}
			if !staged {
				return "cargo: ignored lock for git source " + host
			}
			if !slices.Contains(hosts, host) {
				hosts = append(hosts, host)
			}
			sources[pkg.Source] = host
			hasGit = true
		}
		if hasGit {
			manifests = append(manifests, filepath.Join(filepath.Dir(path), "Cargo.toml"))
		}
	}
	if len(manifests) == 0 || q.Args[0] == "go" {
		return ""
	}
	// Cargo reports resolution failures in free text, which may contain
	// secrets. Name the candidate hosts without echoing the diagnostic.
	candidates := strings.Join(hosts, ", ")
	home, err := cargoHome()
	if err != nil {
		return "cargo: unavailable git source " + candidates
	}
	// Ask Cargo for the exact checkouts, including optional dependencies.
	// Never guess its URL hashes or its rules for deduplicating sources.
	checked := map[string]bool{}
	packages := map[string]bool{}
	for _, manifest := range manifests {
		cmd := exec.CommandContext(ctx, "cargo", "metadata", "--frozen", "--all-features", "--format-version=1", "--manifest-path", filepath.Join("tree", manifest))
		cmd.Dir = filepath.Dir(tree.Name())
		data, err := cmd.Output()
		var result struct {
			Packages []struct {
				Name, Version, Source string
				Manifest              string `json:"manifest_path"`
			}
		}
		if err != nil || json.Unmarshal(data, &result) != nil {
			return "cargo: unavailable git source " + candidates
		}
		for _, pkg := range result.Packages {
			if !strings.HasPrefix(pkg.Source, "git+") {
				continue
			}
			host, ok := sources[pkg.Source]
			if !ok {
				return "cargo: unexpected git source"
			}
			if !checked[pkg.Source] && !safeCargoCheckout(ctx, home, pkg.Manifest) {
				return "cargo: unsafe git source " + host
			}
			checked[pkg.Source] = true
			packages[pkg.Name+"-"+pkg.Version] = true
		}
	}
	for source, host := range sources {
		if !checked[source] {
			return "cargo: unavailable git source " + host
		}
	}
	if !vendorCargo(ctx, tree, manifests, q.Out, packages) || !verifyCargo(ctx, tree, manifests, home) {
		return "cargo: cannot stage git source " + candidates
	}
	return ""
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
	args := []string{"vendor", "--frozen", "--versioned-dirs", "--manifest-path", filepath.Join("tree", manifests[0])}
	for _, manifest := range manifests[1:] {
		args = append(args, "--sync", filepath.Join("tree", manifest))
	}
	cmd := exec.CommandContext(ctx, "cargo", append(args, sources)...)
	cmd.Dir = dir
	data, err := cmd.Output()
	var replacement struct {
		Source map[string]map[string]string `toml:"source"`
	}
	if err != nil || toml.Unmarshal(data, &replacement) != nil || replacement.Source["vendored-sources"]["directory"] != sources {
		return false
	}
	delete(replacement.Source, "crates-io")
	if tree.Mkdir(sources, 0o700) != nil {
		return false
	}
	for name := range packages {
		path := filepath.Join(sources, name)
		if filepath.Base(name) != name || os.Rename(filepath.Join(dir, path), filepath.Join(tree.Name(), path)) != nil {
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

// Prove the snapshot resolves with only the registry before SSH.
func verifyCargo(ctx context.Context, tree *os.Root, manifests []string, home string) bool {
	clean := filepath.Join(filepath.Dir(tree.Name()), "cargo-home")
	if os.Mkdir(clean, 0o700) != nil || os.Symlink(filepath.Join(home, "registry"), filepath.Join(clean, "registry")) != nil {
		return false
	}
	for _, manifest := range manifests {
		cmd := exec.CommandContext(ctx, "cargo", "fetch", "--frozen", "--manifest-path", manifest)
		cmd.Dir = tree.Name()
		cmd.Env = append(os.Environ(), "CARGO_HOME="+clean)
		if cmd.Run() != nil {
			return false
		}
	}
	return true
}
