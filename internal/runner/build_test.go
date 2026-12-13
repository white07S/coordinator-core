package runner

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/white07S/coordinator-core/config"
	"github.com/white07S/coordinator-core/internal/dispatch"
)

func buildFixture(t *testing.T) (config.Runner, string) {
	t.Helper()
	p := newPushRepo(t)
	t.Chdir(p.dir)
	dir := t.TempDir()
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	t.Setenv("GOMODCACHE", filepath.Join(dir, "mod"))
	t.Setenv("CARGO_HOME", filepath.Join(dir, "cargo-home"))
	t.Setenv("BUILD_TEST", dir)
	port := 2222
	cfg := config.Runner{StateDir: dir, BuildHost: &config.BuildHost{
		SSH: "build@build.example.com", Port: &port, AgentIdentityFile: "/agent", CopyIdentityFile: "/copy key", KnownHostsFile: "/known hosts",
		ConnectTimeout: config.Duration{Duration: 10 * time.Second}, MaxDuration: config.Duration{Duration: time.Minute}}}
	return cfg, dir
}

func buildTool(t *testing.T, dir, name, body string) {
	t.Helper()
	path := filepath.Join(dir, name)
	put(t, path, "#!/usr/bin/env python3\nimport os, sys, json, pathlib\nroot = pathlib.Path(os.environ['BUILD_TEST'])\n"+body)
	if err := os.Chmod(path, 0o700); err != nil {
		t.Fatal(err)
	}
}

// The SSH stand-in runs the two actual forced commands locally.
func TestBuildHostProcess(t *testing.T) {
	root := os.Getenv("BUILD_TEST_AGENT")
	if root == "" {
		return
	}
	home, err := os.UserHomeDir()
	if err != nil {
		os.Exit(1)
	}
	a := BuildAgent{Root: root, Home: home, Slots: 1, MaxBytes: 1 << 30, Keep: time.Hour}
	if a.Serve(context.Background(), os.Stdin, os.Stdout) != nil {
		os.Exit(1)
	}
	os.Exit(0)
}

func useBuildHost(t *testing.T, dir string) {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("BUILD_TEST_EXE", exe)
	t.Setenv("GORACE", "atexit_sleep_ms=0")
	buildTool(t, dir, "ssh", `
args = sys.argv[1:]
assert args[args.index("-p")+1] == "2222"
assert 'UserKnownHostsFile="/known hosts"' in args
assert 'StrictHostKeyChecking=yes' in args
key = args[args.index("-i")+1]
host = root/"host"
if key == "/agent":
    os.environ["BUILD_TEST_AGENT"] = str(host)
    os.execl(os.environ["BUILD_TEST_EXE"], "test", "-test.run=^TestBuildHostProcess$")
assert key == "/copy key"
os.environ["SSH_ORIGINAL_COMMAND"] = " ".join(args[args.index("rsync"):])
os.execlp("rrsync","rrsync","-munge","-no-lock",str(host/"copy"))
`)
}

func TestBuildCargo(t *testing.T) {
	needSandbox(t)
	needBuildTools(t, "cargo", "rustc", "rrsync")
	cfg, dir := buildFixture(t)
	useBuildHost(t, dir)
	buildTool(t, dir, "gitleaks", `
with (root/'scans').open('a') as f:
    print(pathlib.Path("scan/files/src/main.rs").exists(), file=f)
print("[]")
`)
	put(t, "Cargo.toml", "[package]\nname = \"demo\"\nversion = \"0.1.0\"\nedition = \"2021\"\n")
	put(t, "src/main.rs", "fn main() {}\n")
	put(t, ".gitignore", "ignored\n")
	for _, name := range []string{"ignored", workerDir + "/.env", reviewDirPrefix + "x/secret.key"} {
		put(t, name, "local")
	}
	put(t, filepath.Join(dir, "cargo-home", "registry", "marker"), "copied")
	put(t, filepath.Join(dir, "cargo-home", "credentials.toml"), "local")
	for _, want := range []string{"Compiling demo", "Fresh demo"} {
		var log bytes.Buffer
		code, err := Build(t.Context(), cfg, []string{"cargo", "build", "--offline", "--verbose"}, []string{"Cargo.lock"}, false, &log, &log)
		if err != nil || code != 0 || !strings.Contains(log.String(), "build: on the build host") || !strings.Contains(log.String(), want) || !exists("Cargo.lock") {
			t.Fatalf("want %s, got %d %v: %s", want, code, err, log.String())
		}
		if err := os.Remove("Cargo.lock"); err != nil {
			t.Fatal(err)
		}
	}
	copied := filepath.Join(dir, "host", "copy")
	for _, name := range []string{"ignored", workerDir, reviewDirPrefix + "x", ".git"} {
		if exists(filepath.Join(copied, "jobs", "work", "in", name)) {
			t.Errorf("copied %s", name)
		}
	}
	if !exists(filepath.Join(copied, "modules", "cargo", "marker")) || exists(filepath.Join(copied, "modules", "cargo", "credentials.toml")) {
		t.Fatal("wrong registry copy")
	}
	if b, err := os.ReadFile(filepath.Join(dir, "scans")); err != nil || string(b) != "True\nFalse\n" {
		t.Fatalf("scanned changed sources: %s %v", b, err)
	}
}

func TestBuildCargoSubfolder(t *testing.T) {
	needSandbox(t)
	needBuildTools(t, "cargo", "rustc", "rrsync")
	cfg, dir := buildFixture(t)
	useBuildHost(t, dir)
	buildTool(t, dir, "gitleaks", `print("[]")`)
	put(t, "api/Cargo.toml", "[package]\nname = \"demo\"\nversion = \"0.1.0\"\nedition = \"2021\"\n")
	put(t, "api/src/main.rs", "fn main() {}\n")
	t.Chdir("api/src")
	// --out is relative to the root, wherever the command starts.
	for _, want := range []string{"Compiling demo", "Fresh demo"} {
		var log bytes.Buffer
		code, err := Build(t.Context(), cfg, []string{"cargo", "build", "--offline", "--verbose"}, []string{"api/Cargo.lock"}, false, &log, &log)
		if err != nil || code != 0 || !strings.Contains(log.String(), "build: on the build host") || !strings.Contains(log.String(), want) || !exists("../Cargo.lock") {
			t.Fatalf("want %s, got %d %v: %s", want, code, err, log.String())
		}
		if err := os.Remove("../Cargo.lock"); err != nil {
			t.Fatal(err)
		}
	}
	if !exists(filepath.Join(dir, "host", "copy", "jobs", "work", "in", "api", "src", "main.rs")) {
		t.Fatal("the whole worktree was not copied under its own name")
	}
}

func TestBuildSubfolderFallbacks(t *testing.T) {
	cfg, dir := buildFixture(t)
	buildTool(t, dir, "gitleaks", `print("[]")`)
	buildTool(t, dir, "go", `
print(os.environ["GOMODCACHE"] if sys.argv[1] == "env" else "ran in " + os.path.basename(os.getcwd()))`)
	// An agent of the earlier protocol refuses the request's new field. A
	// current one can refuse the folder.
	buildTool(t, dir, "ssh", `
q = json.loads(input())
assert q["dir"] == "api" and q["job"] == "work"
if os.environ["MODE"] == "version":
    print(json.dumps({"type":"error","error":'the request: json: unknown field "dir"'}))
    sys.exit(1)
print('{"type":"ready"}', flush=True)
input()
print('{"type":"folder"}', flush=True)
`)
	buildTool(t, dir, "rsync", "pass")
	put(t, "api/main.go", "package main\n")
	put(t, ".gitignore", "ignored/\n")
	put(t, "ignored/file", "x")
	check := func(folder, reason string) {
		t.Helper()
		t.Chdir(folder)
		var log bytes.Buffer
		code, err := Build(t.Context(), cfg, []string{"go", "test"}, nil, false, &log, &log)
		want := "build: locally (" + reason + ")\nran in " + filepath.Base(folder) + "\n"
		if err != nil || code != 0 || !strings.HasSuffix(log.String(), want) {
			t.Fatalf("want %q, got %d %v %q", want, code, err, log.String())
		}
	}
	root, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	for _, mode := range []string{"version", "folder"} {
		t.Setenv("MODE", mode)
		check(filepath.Join(root, "api"), mode)
	}
	// Nothing of it is copied, so there is no connection to make.
	buildTool(t, dir, "ssh", `sys.exit("connected")`)
	check(filepath.Join(root, "ignored"), "folder")
}

func TestBuildTimeLimitCoversFindingTheWorktree(t *testing.T) {
	cfg, dir := buildFixture(t)
	useBuildHost(t, dir)
	buildTool(t, dir, "git", "import time; time.sleep(60)")
	cfg.BuildHost.MaxDuration.Duration = 100 * time.Millisecond
	var log bytes.Buffer
	code, err := Build(t.Context(), cfg, []string{"go", "test"}, nil, false, &log, &log)
	if err != nil || code != 124 || log.String() != "build: remote attempt exceeded max_duration\n" {
		t.Fatalf("got %d %v %q", code, err, log.String())
	}
}

func TestRunnerBuildPromptAndCleanup(t *testing.T) {
	for _, kind := range []string{"claim", "review"} {
		t.Run(kind, func(t *testing.T) {
			cfg, dir := buildFixture(t)
			useBuildHost(t, dir)
			f := newFixture(t)
			f.r.BuildHost, f.r.StateDir = cfg.BuildHost, cfg.StateDir
			f.r.Self, f.r.ConfigPath = "/opt/tools/coordinator", "/srv/shop's files/runner.json"
			if kind == "review" {
				f.action.Payload = reviewPayload()
				f.git.worktree = filepath.Join(f.trees, f.action.Payload.Worktree)
				f.git.head = reviewHead
			}
			p := f.action.Payload
			f.co.queue = []dispatch.Action{f.action}
			f.round(t)
			want := p.Prompt + `

Run builds and tests with the command below. Started in a subfolder of the worktree, it runs
in that folder on the build host too; --out paths stay relative to the worktree root.
Replace the command after -- in these examples with your own.
'/opt/tools/coordinator' build -config '/srv/shop'\''s files/runner.json' -- go test ./...
'/opt/tools/coordinator' build -config '/srv/shop'\''s files/runner.json' -- cargo test --manifest-path api/Cargo.toml
`
			if f.tool.prompt != want {
				t.Fatalf("prompt %q, want %q", f.tool.prompt, want)
			}
			host := BuildAgent{Root: filepath.Join(dir, "host")}
			job := host.job(p.Worktree)
			local := filepath.Join(dir, "builds", p.Worktree)
			put(t, filepath.Join(local, "attempt-old", "tree", "source"), "x")
			put(t, filepath.Join(local, "hashes"), "{}")
			put(t, filepath.Join(job.cache, "data"), "x")
			put(t, filepath.Join(job.in, "source"), "x")
			other := host.job("other")
			put(t, filepath.Join(other.cache, "data"), "x")
			cleanup := dispatch.Action{Kind: "cleanup", Payload: p}
			head := f.git.head
			f.git.head = "another"
			if rep := f.r.do(t.Context(), cleanup); !rep.OK || !exists(local) || !exists(job.cache) || !exists(job.in) {
				t.Fatalf("cleanup of a different worktree: %+v", rep)
			}
			f.git.head = head
			if rep := f.r.do(t.Context(), cleanup); !rep.OK || exists(local) || exists(job.own) || exists(job.copied) || !exists(other.cache) {
				t.Fatalf("cleanup did not remove just this job: %+v", rep)
			}
		})
	}
}

func TestRunnerBuildCleanupWhenHostIsDown(t *testing.T) {
	cfg, dir := buildFixture(t)
	buildTool(t, dir, "ssh", `
with (root/"requests").open("a") as f:
    print(json.loads(input())["op"], file=f)
sys.exit(1)`)
	f := newFixture(t)
	f.r.BuildHost, f.r.StateDir = cfg.BuildHost, cfg.StateDir
	local := filepath.Join(dir, "builds", f.action.Payload.Worktree)
	put(t, filepath.Join(local, "hashes"), "{}")
	cleanup := dispatch.Action{Kind: "cleanup", Payload: f.action.Payload}
	unlock, ok, err := TryLock(filepath.Join(local, "lock"))
	if err != nil || !ok {
		t.Fatalf("lock: %v", err)
	}
	rep := f.r.do(t.Context(), cleanup)
	unlock()
	if !rep.Retry || !exists(local) {
		t.Fatalf("active build: %+v", rep)
	}
	if rep := f.r.do(t.Context(), cleanup); !rep.OK || rep.Retry || exists(local) {
		t.Fatalf("host failure should not prevent local cleanup: %+v", rep)
	}
	if b, err := os.ReadFile(filepath.Join(dir, "requests")); err != nil || string(b) != "remove\n" {
		t.Fatalf("want one removal request, got %q (%v)", b, err)
	}
}

func TestBuildScan(t *testing.T) {
	needBuildTools(t, "gitleaks")
	cfg, dir := buildFixture(t)
	buildTool(t, dir, "go", `
print(os.environ["GOMODCACHE"] if sys.argv[1] == "env" else "ran locally")`)
	buildTool(t, dir, "ssh", `
(root/"connected").touch()
input()
print('{"type":"ready"}', flush=True)
input()
`)
	buildTool(t, dir, "rsync", `
assert (pathlib.Path(sys.argv[-2])/"README.md").is_file()
(root/"sent").touch()
`)
	// A synthetic match for the default rules.
	token := "ghp_" + "tX5Sf4b1LuZ8" + "v0C9iE3R7xN5" + "o4yW6kD8g2pQ"
	check := func(want string, args ...string) {
		t.Helper()
		var log bytes.Buffer
		code, err := Build(t.Context(), cfg, append([]string{"go", "test"}, args...), nil, false, &log, &log)
		if err != nil || code != 0 || !strings.Contains(log.String(), "ran locally") || !strings.Contains(log.String(), "build: locally (secret: "+want+")") || strings.Contains(log.String(), token) || exists(filepath.Join(dir, "connected")) {
			t.Fatalf("want safe local fallback for %s, got %d %v %s", want, code, err, log.String())
		}
	}
	put(t, ".env.production", "empty")
	check(".env.production")
	if err := os.Remove(".env.production"); err != nil {
		t.Fatal(err)
	}
	put(t, ".env.example", "empty")
	check("an argument", "--key="+token)
	put(t, ".gitleaksignore", "scan/files/README.md:github-pat:1\n")
	put(t, ".gitleaks.toml", "[allowlist]\npaths=['.*']\n")
	// First send clean bytes. Then change them without changing size or time.
	changed := token + " # gitleaks:allow\n"
	put(t, "README.md", strings.Repeat("x", len(changed)))
	before, err := os.Stat("README.md")
	if err != nil {
		t.Fatal(err)
	}
	var log bytes.Buffer
	_, err = Build(t.Context(), cfg, []string{"go", "test"}, nil, false, &log, &log)
	if err != nil || !exists(filepath.Join(dir, "sent")) || !exists(filepath.Join(dir, "builds", "work", "hashes")) {
		t.Fatalf("clean source not copied: %v %s", err, log.String())
	}
	if err := os.Remove(filepath.Join(dir, "connected")); err != nil {
		t.Fatal(err)
	}
	put(t, "README.md", changed)
	if err := os.Chtimes("README.md", before.ModTime(), before.ModTime()); err != nil {
		t.Fatal(err)
	}
	check("README.md")
	put(t, "README.md", "clean")
	put(t, token, "clean")
	check("a file name")
	if err := os.Remove(token); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(token, "link"); err != nil {
		t.Fatal(err)
	}
	check("a file name")
}

func TestBuildScanErrors(t *testing.T) {
	cfg, dir := buildFixture(t)
	buildTool(t, dir, "go", `print("local command")`)
	buildTool(t, dir, "ssh", `(root/"connected").touch()`)
	git, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(git, filepath.Join(dir, "git")); err != nil {
		t.Fatal(err)
	}
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(python, filepath.Join(dir, "python3")); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	check := func() {
		t.Helper()
		var log bytes.Buffer
		code, err := Build(t.Context(), cfg, []string{"go", "test"}, nil, false, &log, &log)
		if err != nil || code != 0 || !strings.Contains(log.String(), "local command") || !strings.Contains(log.String(), "build: locally (secret:") || exists(filepath.Join(dir, "connected")) {
			t.Fatalf("scan failure sent data or did not run locally: %d %v %s", code, err, log.String())
		}
	}
	check() // scanner absent
	buildTool(t, dir, "gitleaks", `print("[]")
print("warning", file=sys.stderr)`)
	check()
	buildTool(t, dir, "gitleaks", `print("[]")
sys.exit(2)`)
	check()
	buildTool(t, dir, "gitleaks", `print("[]")`)
	if err := os.Chmod("README.md", 0); err != nil {
		t.Fatal(err)
	}
	check()
}

func TestBuildClearsOnlyIdleAttempts(t *testing.T) {
	cfg, dir := buildFixture(t)
	buildTool(t, dir, "go", "pass")
	buildTool(t, dir, "gitleaks", `print("[]")`)
	put(t, ".env", "local") // refuse the copy before contacting a host
	job := filepath.Join(dir, "builds", "work")
	stale := filepath.Join(job, "attempt-old")
	other := filepath.Join(dir, "builds", "other", "attempt-old")
	cache := filepath.Join(job, "hashes")
	for _, path := range []string{stale, other, filepath.Join(job, "attempt-second")} {
		put(t, filepath.Join(path, "tree", "source"), "x")
	}
	put(t, cache, "{}")
	run := func(want string) {
		t.Helper()
		var log bytes.Buffer
		code, err := Build(t.Context(), cfg, []string{"go", "test"}, nil, false, &log, &log)
		if err != nil || code != 0 || !strings.Contains(log.String(), want) {
			t.Fatalf("want %q, got %d %v %s", want, code, err, log.String())
		}
	}
	unlock, ok, err := TryLock(filepath.Join(job, "lock"))
	if err != nil || !ok {
		t.Fatalf("lock: %v", err)
	}
	run("busy")
	unlock()
	if !exists(stale) {
		t.Fatal("removed an active attempt")
	}
	run("secret: .env")
	if exists(stale) || exists(filepath.Join(job, "attempt-second")) || !exists(other) || !exists(cache) {
		t.Fatal("expected only this job's attempts to be removed")
	}
}

func TestBuildFallbacks(t *testing.T) {
	cfg, dir := buildFixture(t)
	buildTool(t, dir, "gitleaks", `print("[]")`)
	buildTool(t, dir, "go", `
if sys.argv[1:] == ["env","GOMODCACHE"]:
    print(os.environ["GOMODCACHE"])
elif sys.argv[1] == "test":
    print("local")
    sys.exit(3)
else:
    print("version")
`)
	buildTool(t, dir, "ssh", `
import time, base64
assert sys.argv[sys.argv.index("-p")+1] == "2222"
assert sys.argv[sys.argv.index("-i")+1] == "/agent"
mode = os.environ["MODE"]
q = json.loads(input())
assert q["args"] == ["go","test","a b"]
if mode == "timeout":
    time.sleep(20)
if mode == "absent":
    sys.exit(1)
if mode in ("full","busy"):
    print(json.dumps({"type":mode}))
    sys.exit()
print('{"type":"ready"}',flush=True)
assert json.loads(input())["step"] == "toolchain"
print(json.dumps({"type":"toolchain","toolchain":{"go version":"other" if mode == "toolchain" else "version","go env GOOS GOARCH":"version"}}),flush=True)
if mode == "toolchain":
    sys.exit()
assert json.loads(input())["step"] == "run"
print(json.dumps({"type":"output","stream":"stdout","data":base64.b64encode(b"remote\n").decode()}),flush=True)
if mode != "lost":
    print('{"type":"exit","exit":8}')
`)
	buildTool(t, dir, "rsync", `
args = sys.argv
shell = args[args.index("-e")+1]
assert "-p 2222" in shell and "'/copy key'" in shell
mode = os.environ["MODE"]
if mode == "copy":
    sys.exit(1)
if args[-2].startswith("build@"):
    dest = pathlib.Path(args[-1])
    dest.mkdir()
    if mode != "missing":
        (dest/"result.json").write_text(json.dumps({"exit":0 if mode=="wrong" else 8}))
`)
	for _, mode := range []string{"busy", "full", "absent", "copy", "toolchain", "lost", "missing", "wrong", "failed", "timeout"} {
		t.Run(mode, func(t *testing.T) {
			t.Setenv("MODE", mode)
			if mode == "timeout" {
				cfg.BuildHost.MaxDuration.Duration = time.Second
			}
			var out, log bytes.Buffer
			code, err := Build(t.Context(), cfg, []string{"go", "test", "a b"}, nil, false, &out, &log)
			want, reason, output := 3, mode, "local\n"
			switch mode {
			case "copy":
				reason = "absent"
			case "lost", "missing", "wrong":
				reason, output = "lost", "remote\nlocal\n"
			case "failed":
				want, reason, output = 8, "on the build host", "remote\n"
			case "timeout":
				want, reason, output = 124, "max_duration", ""
			}
			if want == 3 {
				reason = "locally (" + reason + ")"
			}
			if err != nil || code != want || out.String() != output || !strings.Contains(log.String(), reason) {
				t.Fatalf("got %d %v %q %q", code, err, out.String(), log.String())
			}
		})
	}
}

func TestBuildInstallsOnlyRequestedFilesWithoutLinks(t *testing.T) {
	src, dst := t.TempDir(), t.TempDir()
	for _, p := range []string{"good", "linked", "behind/new/file", "extra"} {
		put(t, filepath.Join(src, p), "built")
	}
	put(t, filepath.Join(dst, ".git", "config"), "original")
	for link, target := range map[string]string{"linked": ".git/config", "behind": ".git"} {
		if err := os.Symlink(target, filepath.Join(dst, link)); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink("good", filepath.Join(src, "remote-link")); err != nil {
		t.Fatal(err)
	}
	if err := returnFiles(src, dst, []string{"good", "linked", "behind/new/file", "remote-link"}); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{".git/new", "extra", "remote-link"} {
		if exists(filepath.Join(dst, p)) {
			t.Errorf("unexpected file %s", p)
		}
	}
	for p, want := range map[string]string{"good": "built", ".git/config": "original"} {
		if b, err := os.ReadFile(filepath.Join(dst, p)); err != nil || string(b) != want {
			t.Errorf("%s: %q, %v", p, b, err)
		}
	}
}
