package runner

import (
	"bytes"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/white07S/coordinator-core/config"
)

func cargoGitFixture(t *testing.T) (config.Runner, string, string) {
	t.Helper()
	needBuildTools(t, "cargo", "rustc")
	cfg, dir := buildFixture(t)
	dep := newPushRepo(t)
	dep.commit("library", "Cargo.toml", "[package]\nname='library'\nversion='0.1.0'\nedition='2021'\n")
	dep.commit("value", "src/lib.rs", "pub fn value() -> u8 { 42 }\n")
	// A hash next to this file name can look like a credential to Gitleaks.
	dep.commit("token type", "src/token.rs", "pub struct Token;\n")
	dep.git("tag", "v1")
	put(t, "api/Cargo.toml", "[workspace]\nmembers=['app']\nresolver='2'\n")
	put(t, "api/app/Cargo.toml", `[package]
name = "app"
version = "0.1.0"
edition = "2021"
[dependencies]
library = { git = "https://example.com/library", tag = "v1" }
`)
	put(t, "api/app/src/lib.rs", "#[test] fn value() { assert_eq!(library::value(), 42); }\n")
	// Fetch the tag from a local repository, without a network or a
	// persistent rewrite in either of Cargo's repositories.
	local := (&url.URL{Scheme: "file", Path: dep.dir}).String()
	env := []string{"CARGO_NET_OFFLINE=false", "CARGO_NET_GIT_FETCH_WITH_CLI=true", "GIT_CONFIG_COUNT=1",
		"GIT_CONFIG_KEY_0=url." + local + ".insteadOf", "GIT_CONFIG_VALUE_0=https://example.com/library"}
	if _, err := Exec(t.Context(), env, "cargo", "fetch", "--manifest-path", "api/Cargo.toml"); err != nil {
		t.Fatal(err)
	}
	return cfg, dir, dep.git("rev-parse", "HEAD")
}

func TestBuildCargoGitChecksum(t *testing.T) {
	_, dir, _ := cargoGitFixture(t)
	buildTool(t, dir, "gitleaks", `print("[]")`)
	job := t.TempDir()
	q := BuildRequest{Args: []string{"cargo", "test", "--manifest-path", "api/Cargo.toml"}}
	if why := stageBuild(t.Context(), ".", job, "", q); why != "" {
		t.Fatal(why)
	}
	data, err := os.ReadFile(filepath.Join(job, "tree", ".cargo/build-sources/library-0.1.0/.cargo-checksum.json"))
	if err != nil || string(data) != `{"files":{},"package":null}` {
		t.Fatalf("staged checksum: %q, %v", data, err)
	}
}

// From a member's folder, Cargo finds the workspace whose lock to stage.
func TestBuildCargoGitSubfolder(t *testing.T) {
	_, dir, _ := cargoGitFixture(t)
	buildTool(t, dir, "gitleaks", `print("[]")`)
	for _, q := range []BuildRequest{
		{Dir: "api/app", Args: []string{"cargo", "test"}},
		{Dir: "api/app/src", Args: []string{"cargo", "test", "--manifest-path", "../Cargo.toml"}},
	} {
		job := t.TempDir()
		if why := stageBuild(t.Context(), ".", job, "", q); why != "" {
			t.Fatal(q.Dir, why)
		}
		if !exists(filepath.Join(job, "tree", ".cargo/build-sources/library-0.1.0/src/lib.rs")) {
			t.Error(q.Dir, "the Git source was not staged")
		}
	}
}

func TestBuildCargoGitScan(t *testing.T) {
	needBuildTools(t, "gitleaks")
	cargoGitFixture(t)
	job := t.TempDir()
	q := BuildRequest{Args: []string{"cargo", "test", "--manifest-path", "api/Cargo.toml"}}
	if why := stageBuild(t.Context(), ".", job, "", q); why != "" {
		t.Fatal(why)
	}
	for _, name := range []string{"src/token.rs", ".cargo-checksum.json"} {
		if !exists(filepath.Join(job, "scan/files/.cargo/build-sources/library-0.1.0", name)) {
			t.Errorf("missing from scan: %s", name)
		}
	}
}

func TestBuildCargoGit(t *testing.T) {
	needSandbox(t)
	needBuildTools(t, "rrsync")
	cfg, dir, _ := cargoGitFixture(t)
	useBuildHost(t, dir)
	buildTool(t, dir, "gitleaks", `
with (root/'scans').open('a') as f:
    print(pathlib.Path("scan/files/.cargo/build-sources/library-0.1.0/src/lib.rs").exists(), file=f)
print("[]")
`)
	const settings = "[build]\njobs = 1\n"
	put(t, ".cargo/config.toml", settings)
	for _, want := range []string{"Compiling library", "Fresh library"} {
		var log bytes.Buffer
		code, err := Build(t.Context(), cfg, []string{"cargo", "test", "--frozen", "--verbose", "--manifest-path", "api/Cargo.toml"}, nil, false, &log, &log)
		if err != nil || code != 0 || !strings.Contains(log.String(), "build: on the build host") || !strings.Contains(log.String(), want) || !strings.Contains(log.String(), "1 passed") {
			t.Fatalf("want %s, got %d %v: %s", want, code, err, log.String())
		}
	}
	if data, err := os.ReadFile(".cargo/config.toml"); err != nil || string(data) != settings || exists(".cargo/build-sources") {
		t.Fatal("modified worktree")
	}
	if data, err := os.ReadFile(filepath.Join(dir, "scans")); err != nil || string(data) != "True\nFalse\n" {
		t.Fatalf("scan of changed git sources: %s %v", data, err)
	}
	copied := filepath.Join(dir, "host", "copy")
	if exists(filepath.Join(copied, "modules", "git")) || exists(filepath.Join(copied, "modules", "cargo", "git")) {
		t.Fatal("copied git cache")
	}
}

// Keep Cargo's staging commands real and intercept the local test so its
// own output cannot hide an unredacted diagnostic from the build client.
func stubCargoFallback(t *testing.T, dir string) {
	t.Helper()
	buildTool(t, dir, "ssh", `(root/"connected").touch()`)
	buildTool(t, dir, "cargo", `
if sys.argv[1]=="test":
    print("local test")
elif sys.argv[1]=="fetch" and (root/"fail-fetch").exists():
    sys.exit("private diagnostic")
else:
    os.environ["PATH"]=os.environ["PATH"].split(os.pathsep,1)[1]
    os.execvp("cargo",["cargo"]+sys.argv[1:])
`)
}

func TestBuildCargoGitFallback(t *testing.T) {
	cfg, dir, _ := cargoGitFixture(t)
	stubCargoFallback(t, dir)
	check := func(reason string) {
		t.Helper()
		reason += " for api/Cargo.toml. Run cargo fetch --locked --manifest-path api/Cargo.toml"
		var log bytes.Buffer
		code, err := Build(t.Context(), cfg, []string{"cargo", "test", "--manifest-path", "api/Cargo.toml"}, nil, false, &log, &log)
		if err != nil || code != 0 || log.String() != "build: locally ("+reason+")\nlocal test\n" || exists(filepath.Join(dir, "connected")) {
			t.Fatalf("want local build for %s, got %d %v: %s", reason, code, err, log.String())
		}
	}
	git := filepath.Join(os.Getenv("CARGO_HOME"), "git")
	for _, pattern := range []string{"db/*/config", "checkouts/*/*/.git/config"} {
		paths, err := filepath.Glob(filepath.Join(git, pattern))
		if err != nil || len(paths) != 1 {
			t.Fatalf("configs: %v %v", paths, err)
		}
		path := paths[0]
		original, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		for _, setting := range []string{
			"[credential]\nhelper = store",
			"[http]\nextraHeader = Authorization: example",
			"[url \"https://example.org/\"]\ninsteadOf = https://example.com/",
			"[remote \"origin\"]\nurl = https://private@example.com/library",
		} {
			put(t, path, string(original)+"\n"+setting+"\n")
			check("cargo: unsafe git source example.com")
		}
		put(t, path, string(original))
		if filepath.Base(filepath.Dir(path)) == ".git" {
			link := filepath.Join(filepath.Dir(filepath.Dir(path)), "external")
			if err := os.Symlink(filepath.Join(dir, "cargo"), link); err != nil {
				t.Fatal(err)
			}
			check("cargo: unsafe git source example.com")
			if err := os.Remove(link); err != nil {
				t.Fatal(err)
			}
		}
	}
	put(t, ".gitignore", "Cargo.lock\n")
	check("cargo: ignored lock for git source example.com")
	put(t, ".gitignore", "")
	put(t, filepath.Join(dir, "fail-fetch"), "")
	check("cargo: offline check failed")
	put(t, ".cargo/build-sources/existing", "keep")
	check("cargo: vendor failed")
	if err := os.RemoveAll(git); err != nil {
		t.Fatal(err)
	}
	check("cargo: metadata failed with git sources from example.com")
}

func TestBuildCargoGitUserInfo(t *testing.T) {
	cfg, dir := buildFixture(t)
	buildTool(t, dir, "ssh", `(root/"connected").touch()`)
	buildTool(t, dir, "cargo", `print("local test")`)
	put(t, "Cargo.lock", `[[package]]
name = "demo"
version = "0.1.0"
source = "git+https://user:private@example.com/demo?tag=v1#0123456789012345678901234567890123456789"
`)
	var log bytes.Buffer
	code, err := Build(t.Context(), cfg, []string{"cargo", "test"}, nil, false, &log, &log)
	if err != nil || code != 0 || log.String() != "build: locally (cargo: unsafe git source example.com for Cargo.toml. Run cargo fetch --locked --manifest-path Cargo.toml)\nlocal test\n" || exists(filepath.Join(dir, "connected")) {
		t.Fatalf("expected redacted fallback, got %d %v: %s", code, err, log.String())
	}
}

func TestBuildCargoGitWorkspaces(t *testing.T) {
	needSandbox(t)
	needBuildTools(t, "rrsync")
	cfg, dir, rev := cargoGitFixture(t)
	useBuildHost(t, dir)
	buildTool(t, dir, "gitleaks", `print("[]")`)

	// The root workspace has the same tag as api, but its Windows-only
	// crate is locked and missing from the isolated registry cache.
	put(t, "Cargo.toml", `[workspace]
exclude = ["api"]
[package]
name = "other"
version = "0.1.0"
edition = "2021"
[dependencies]
library = { git = "https://example.com/library", tag = "v1" }
[target.'cfg(windows)'.dependencies]
platform = "1"
`)
	put(t, "src/lib.rs", "")
	put(t, "Cargo.lock", `version = 4

[[package]]
name = "library"
version = "0.1.0"
source = "git+https://example.com/library?tag=v1#`+rev+`"

[[package]]
name = "other"
version = "0.1.0"
dependencies = ["library", "platform"]

[[package]]
name = "platform"
version = "1.0.0"
source = "registry+https://github.com/rust-lang/crates.io-index"
checksum = "`+strings.Repeat("0", 64)+`"
`)
	if out, err := Exec(t.Context(), nil, "cargo", "metadata", "--frozen", "--all-features", "--format-version=1"); err == nil || !bytes.Contains(out, []byte("platform")) {
		t.Fatalf("expected missing registry package, got %v: %s", err, out)
	}
	for _, selection := range [][]string{{"--manifest-path", "api/Cargo.toml"}, {"--manifest-path=api/app/Cargo.toml"}} {
		var log bytes.Buffer
		args := append([]string{"cargo", "test", "--frozen"}, selection...)
		code, err := Build(t.Context(), cfg, args, nil, false, &log, &log)
		if err != nil || code != 0 || !strings.Contains(log.String(), "build: on the build host") || !strings.Contains(log.String(), "1 passed") {
			t.Fatalf("want api on host, got %d %v: %s", code, err, log.String())
		}
	}
	stubCargoFallback(t, dir)
	buildTool(t, dir, "just", `print("local test")`)
	for _, args := range [][]string{
		{"cargo", "test", "--manifest-path", "Cargo.toml"},
		{"cargo", "test", "--", "--manifest-path", "api/Cargo.toml"},
		{"just", "test", "--manifest-path", "api/Cargo.toml"},
	} {
		var log bytes.Buffer
		code, err := Build(t.Context(), cfg, args, nil, false, &log, &log)
		const want = "build: locally (cargo: metadata failed with git sources from example.com for Cargo.toml. Run cargo fetch --locked --manifest-path Cargo.toml)\nlocal test\n"
		if err != nil || code != 0 || log.String() != want || exists(filepath.Join(dir, "connected")) {
			t.Fatalf("want root fallback for %v, got %d %v: %s", args, code, err, log.String())
		}
	}
}

func TestBuildCargoLockScope(t *testing.T) {
	_, dir := buildFixture(t)
	buildTool(t, dir, "gitleaks", `print("[]")`)
	put(t, "Cargo.toml", "[workspace]\n")
	put(t, "Cargo.lock", "version = 4\n")
	put(t, "fixtures/Cargo.lock", "bad TOML")
	for _, tc := range []struct {
		command string
		want    string
	}{
		{"cargo", ""},
		{"go", ""},
		{"just", "cargo: unreadable lock file for fixtures/Cargo.toml. Run cargo fetch --locked --manifest-path fixtures/Cargo.toml"},
	} {
		q := BuildRequest{Args: []string{tc.command, "test"}}
		if why := stageBuild(t.Context(), ".", t.TempDir(), "", q); why != tc.want {
			t.Errorf("%s staging: got %q, want %q", tc.command, why, tc.want)
		}
	}

	// Refuse credentials before Cargo sees the tree, but still scan the name.
	put(t, "private.pem", "local")
	job := t.TempDir()
	q := BuildRequest{Args: []string{"just", "test"}}
	if why := stageBuild(t.Context(), ".", job, "", q); why != "secret: private.pem" || exists(filepath.Join(job, "tree", "private.pem")) {
		t.Fatalf("credential file reached staging or was not refused: %q", why)
	}
}
