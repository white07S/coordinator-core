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

func cargoGitFixture(t *testing.T) (config.Runner, string) {
	t.Helper()
	needBuildTools(t, "cargo", "rustc")
	cfg, dir := buildFixture(t)
	dep := newPushRepo(t)
	dep.commit("library", "Cargo.toml", "[package]\nname='library'\nversion='0.1.0'\nedition='2021'\n")
	dep.commit("value", "src/lib.rs", "pub fn value() -> u8 { 42 }\n")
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
	env := []string{"CARGO_NET_GIT_FETCH_WITH_CLI=true", "GIT_CONFIG_COUNT=1",
		"GIT_CONFIG_KEY_0=url." + local + ".insteadOf", "GIT_CONFIG_VALUE_0=https://example.com/library"}
	if _, err := Exec(t.Context(), env, "cargo", "fetch", "--manifest-path", "api/Cargo.toml"); err != nil {
		t.Fatal(err)
	}
	return cfg, dir
}

func TestBuildCargoGit(t *testing.T) {
	needSandbox(t)
	needBuildTools(t, "rrsync")
	cfg, dir := cargoGitFixture(t)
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

func TestBuildCargoGitFallback(t *testing.T) {
	cfg, dir := cargoGitFixture(t)
	buildTool(t, dir, "ssh", `(root/"connected").touch()`)
	buildTool(t, dir, "cargo", `
if sys.argv[1]=="test":
    print("local test")
else:
    os.environ["PATH"]=os.environ["PATH"].split(os.pathsep,1)[1]
    os.execvp("cargo",["cargo"]+sys.argv[1:])
`)
	check := func(reason string) {
		t.Helper()
		var log bytes.Buffer
		code, err := Build(t.Context(), cfg, []string{"cargo", "test", "--manifest-path", "api/Cargo.toml"}, nil, false, &log, &log)
		if err != nil || code != 0 || !strings.Contains(log.String(), "build: locally ("+reason+")") || !strings.Contains(log.String(), "local test") || exists(filepath.Join(dir, "connected")) {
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
	put(t, ".cargo/build-sources/existing", "keep")
	check("cargo: cannot stage git source example.com")
	if err := os.RemoveAll(git); err != nil {
		t.Fatal(err)
	}
	check("cargo: unavailable git source example.com")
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
	if err != nil || code != 0 || log.String() != "build: locally (cargo: unsafe git source example.com)\nlocal test\n" || exists(filepath.Join(dir, "connected")) {
		t.Fatalf("expected redacted fallback, got %d %v: %s", code, err, log.String())
	}
}
