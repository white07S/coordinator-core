package runner

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/white07S/coordinator-core/internal/dispatch"
)

// pushRepo is a clone with its remote: what is committed in it is pushed to a bare repository.
type pushRepo struct {
	t    *testing.T
	dir  string
	deny string // the deny-list file
}

func newPushRepo(t *testing.T) *pushRepo {
	t.Helper()
	root := t.TempDir()
	p := &pushRepo{t: t, dir: filepath.Join(root, "work"), deny: filepath.Join(root, "deny")}
	t.Setenv("GIT_CONFIG_GLOBAL", "/dev/null")
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	for _, k := range []string{"GIT_AUTHOR_NAME", "GIT_COMMITTER_NAME"} {
		t.Setenv(k, "acme")
	}
	for _, k := range []string{"GIT_AUTHOR_EMAIL", "GIT_COMMITTER_EMAIL"} {
		t.Setenv(k, "user@example.com")
	}
	if err := os.WriteFile(p.deny, []byte("secret-word\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	remote := filepath.Join(root, "remote.git")
	for _, args := range [][]string{{"init", "-q", "--bare", "-b", "main", remote}, {"clone", "-q", remote, p.dir}} {
		if out, err := exec.Command("git", args...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %s", args, out)
		}
	}
	p.commit("start", "README.md", "hello\n")
	p.git("push", "-q", "origin", "HEAD:main")
	p.git("checkout", "-q", "-b", "work")
	return p
}

func (p *pushRepo) git(args ...string) string {
	p.t.Helper()
	out, err := exec.Command("git", append([]string{"-C", p.dir}, args...)...).CombinedOutput()
	if err != nil {
		p.t.Fatalf("git %v: %s", args, out)
	}
	return strings.TrimSpace(string(out))
}

func (p *pushRepo) write(name, text string) {
	p.t.Helper()
	full := filepath.Join(p.dir, name)
	if err := os.MkdirAll(filepath.Dir(full), 0o700); err != nil {
		p.t.Fatal(err)
	}
	if err := os.WriteFile(full, []byte(text), 0o600); err != nil {
		p.t.Fatal(err)
	}
}

func (p *pushRepo) commit(message, name, text string) {
	p.t.Helper()
	p.write(name, text)
	p.git("add", "-f", name)
	p.git("commit", "-q", "-m", message)
}

func (p *pushRepo) check(c PushCheck) string {
	p.t.Helper()
	c.DenyListFile = p.deny
	head := p.git("rev-parse", "HEAD")
	err := c.Check(context.Background(), p.dir, "origin", []PushedRef{{LocalRef: "refs/heads/work", LocalSHA: head,
		RemoteRef: "refs/heads/work", RemoteSHA: strings.Repeat("0", 40)}})
	if err != nil {
		return err.Error()
	}
	return ""
}

func TestPushCheckRefuses(t *testing.T) {
	for name, c := range map[string]struct {
		make func(p *pushRepo)
		want []string
	}{
		"build folder": {func(p *pushRepo) {
			p.write("sub/target-x/a", "1")
			p.write("sub/target-x/b", "2")
			p.git("add", "-f", "sub")
			p.git("commit", "-q", "-m", "work: build")
		}, []string{`build output: "sub/target-x/" (2 files)`}},
		"node_modules":   {func(p *pushRepo) { p.commit("work: x", "web/node_modules/m/i.js", "x") }, []string{`"web/node_modules/"`}},
		"a large file":   {func(p *pushRepo) { p.commit("work: x", "big.bin", strings.Repeat("x", 101)) }, []string{`size limit of 100 bytes: "big.bin"`}},
		"private text":   {func(p *pushRepo) { p.commit("work: x", "notes.md", "the Secret-Word\n") }, []string{`'notes.md': deny-list entry 1`}},
		"a private name": {func(p *pushRepo) { p.commit("work: x", "secret-word.md", "x") }, []string{`'secret-word.md': deny-list entry 1 in its name`}},
		"a message":      {func(p *pushRepo) { p.commit("work: secret-word", "x", "x") }, []string{"deny-list entry 1"}},
		"a trailer":      {func(p *pushRepo) { p.commit("work: x\n\nCo-Authored-By: a <a@example.com>", "x", "x") }, []string{"trailer is not allowed"}},
		"added then removed": {func(p *pushRepo) {
			p.commit("work: add", "target/out", "x")
			p.git("rm", "-q", "-r", "target")
			p.git("commit", "-q", "-m", "work: remove")
		}, []string{`"target/"`}},
		"added by a merge itself": {func(p *pushRepo) {
			p.commit("work: mine", "mine", "1")
			p.git("checkout", "-q", "main")
			p.commit("main: theirs", "theirs", "2")
			p.git("push", "-q", "origin", "main")
			p.git("checkout", "-q", "work")
			p.git("merge", "-q", "--no-commit", "main")
			p.write("target/out", "x")
			p.git("add", "-f", "target")
			p.git("commit", "-q", "-m", "work: merge")
		}, []string{`"target/"`}},
	} {
		t.Run(name, func(t *testing.T) {
			p := newPushRepo(t)
			c.make(p)
			got := p.check(PushCheck{MaxFileBytes: 100})
			for _, want := range c.want {
				if !strings.Contains(got, want) {
					t.Fatalf("refusal lacks %q:\n%s", want, got)
				}
			}
			if strings.Contains(strings.ToLower(got), "the secret-word") {
				t.Fatalf("the refusal repeats the file's text:\n%s", got)
			}
		})
	}
}

// The built-in folder names refuse folders only, the built-in file names the file only.
func TestPushCheckBuildOutputNames(t *testing.T) {
	for file, want := range map[string]string{
		"src/target.rs":         "",
		"src/target_weights.rs": "",
		"foo.o/a.rs":            "",
		"target/x":              "target/",
		"rust/target-w/y":       "rust/target-w/",
		"web/node_modules/a.js": "web/node_modules/",
		"a/b.o":                 "a/b.o",
		"x/lib.rlib":            "x/lib.rlib",
		"x/m.rmeta":             "x/m.rmeta",
	} {
		t.Run(file, func(t *testing.T) {
			p := newPushRepo(t)
			p.commit("work: x", file, "x")
			got := p.check(PushCheck{})
			if want == "" && got != "" || want != "" && !strings.Contains(got, `build output: "`+want+`"`) {
				t.Fatalf("want %q refused, got:\n%s", want, got)
			}
		})
	}
}

// What is committed counts, not the working tree; what the remote has already is not checked
// again; a name that only holds "target" further in is no build output.
func TestPushCheckPasses(t *testing.T) {
	p := newPushRepo(t)
	p.git("checkout", "-q", "main")
	p.commit("main: published", "target/old", "x")
	p.git("push", "-q", "origin", "main")
	p.git("checkout", "-q", "work")
	p.commit("work: mine", "internal/retarget_test.go", "package x\n")
	p.git("merge", "-q", "--no-edit", "main")
	p.write("target/new", "not committed")
	p.write("internal/retarget_test.go", "secret-word, not committed")
	if got := p.check(PushCheck{}); got != "" {
		t.Fatalf("refused:\n%s", got)
	}
}

// The runner's file adds patterns; none it gives, an empty list too, takes a built-in one away.
func TestPushCheckBuildOutputAdds(t *testing.T) {
	p := newPushRepo(t)
	p.commit("work: x", "target/out", "x")
	p.commit("work: y", "web/dist/a.js", "x")
	p.commit("work: z", "web/app.log", "x")
	for _, list := range [][]string{{}, {"dist", "*.log"}} {
		got := p.check(PushCheck{BuildOutput: list})
		added := len(list) > 0 // a configured pattern matches a folder or a file name
		if !strings.Contains(got, `"target/"`) || strings.Contains(got, `"web/dist/"`) != added ||
			strings.Contains(got, `"web/app.log"`) != added {
			t.Fatalf("with %q:\n%s", list, got)
		}
	}
}

// What the remote holds now counts, not what the repository last saw there.
func TestPushCheckAsksTheRemote(t *testing.T) {
	for name, change := range map[string][]string{
		"deleted":   {"update-ref", "-d", "refs/heads/old"},
		"rewritten": {"update-ref", "refs/heads/old", "refs/heads/main"},
	} {
		t.Run(name, func(t *testing.T) {
			p := newPushRepo(t)
			p.commit("work: build", "target/out", "x")
			p.git("push", "-q", "origin", "HEAD:old")
			p.commit("work: code", "code", "x")
			if got := p.check(PushCheck{}); got != "" {
				t.Fatalf("what the remote holds was checked again:\n%s", got)
			}
			p.git(append([]string{"-C", p.git("remote", "get-url", "origin")}, change...)...)
			if p.git("rev-parse", "refs/remotes/origin/old") == "" {
				t.Fatal("no stale remote-tracking ref")
			}
			if got := p.check(PushCheck{}); !strings.Contains(got, `"target/"`) {
				t.Fatalf("passed: %q", got)
			}
		})
	}
}

// A base that moved on the remote since the last fetch does not have its history checked again.
func TestPushCheckRemoteAhead(t *testing.T) {
	p := newPushRepo(t)
	p.git("checkout", "-q", "main")
	p.commit("main: published", "target/old", "x")
	p.git("push", "-q", "origin", "main")
	other := filepath.Join(t.TempDir(), "other")
	p.git("clone", "-q", p.git("remote", "get-url", "origin"), other)
	p.git("-C", other, "commit", "-q", "--allow-empty", "-m", "main: further")
	p.git("-C", other, "push", "-q", "origin", "main")
	p.git("checkout", "-q", "-b", "next")
	p.commit("work: mine", "mine", "x")
	if got := p.check(PushCheck{}); got != "" {
		t.Fatalf("refused:\n%s", got)
	}
}

func TestPushCheckDenyListAtStart(t *testing.T) {
	dir := t.TempDir()
	file := func(name string, mode os.FileMode) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte("word:Zanzibar\n"), mode); err != nil {
			t.Fatal(err)
		}
		return p
	}
	for _, c := range []struct {
		name, path string
		refused    bool
	}{
		{"unset", "", false},
		{"readable", file("list", 0o600), false},
		{"missing", filepath.Join(dir, "absent"), true},
		{"a directory", dir, true},
		{"unreadable", file("closed", 0), true},
	} {
		t.Run(c.name, func(t *testing.T) {
			if c.name == "unreadable" && os.Geteuid() == 0 {
				t.Skip("root reads any file")
			}
			err := PushCheck{DenyListFile: c.path}.CheckDenyList()
			if !c.refused {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), "push_check.deny_list_file") {
				t.Fatalf("got %v", err)
			}
		})
	}
}

func TestPushCheckFailsClosed(t *testing.T) {
	p := newPushRepo(t)
	p.commit("work: x", "x", "x")
	p.deny = filepath.Join(p.dir, "missing")
	if got := p.check(PushCheck{}); !strings.Contains(got, "could not run") {
		t.Fatalf("a missing deny-list passed: %q", got)
	}
}

// The hooks in a real push: a session's environment turns them on, git runs the check, and the
// repository's own hooks still run.
func TestPushHooks(t *testing.T) {
	p := newPushRepo(t)
	state, bin := t.TempDir(), filepath.Join(t.TempDir(), "it's")
	if out, err := exec.Command("go", "build", "-o", bin, "../../cmd/coordinator").CombinedOutput(); err != nil {
		t.Fatalf("build: %s", out)
	}
	hooks, err := installPushHooks(state, bin, PushCheck{DenyListFile: p.deny})
	if err != nil {
		t.Fatal(err)
	}
	ran := filepath.Join(t.TempDir(), "ran")
	for _, name := range []string{"pre-push", "commit-msg"} {
		p.write(".githooks/"+name, "#!/bin/sh\necho "+name+" >>'"+ran+"'\n")
		if err := os.Chmod(filepath.Join(p.dir, ".githooks", name), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	p.git("config", "core.hooksPath", ".githooks")
	if err := os.Mkdir(filepath.Join(p.dir, workerDir), 0o700); err != nil {
		t.Fatal(err)
	}
	env, _, err := sessionEnv("token", Spec{Hooks: hooks, Worktree: p.dir, Payload: dispatch.Payload{}})
	if err != nil {
		t.Fatal(err)
	}
	for k, v := range env {
		if strings.HasPrefix(k, "GIT_CONFIG_") {
			t.Setenv(k, v)
		}
	}
	push := func() (string, error) {
		out, err := exec.Command("git", "-C", p.dir, "push", "origin", "work").CombinedOutput()
		return string(out), err
	}
	p.commit("work: build", "target/out", "x")
	out, err := push()
	if err == nil || !strings.Contains(out, `"target/"`) || !strings.Contains(out, "rewrite those commits") {
		t.Fatalf("push: %v\n%s", err, out)
	}
	p.git("reset", "-q", "--hard", "HEAD~1")
	p.commit("work: code", "code", "x")
	if out, err := push(); err != nil {
		t.Fatalf("push: %v\n%s", err, out)
	}
	b, _ := os.ReadFile(ran)
	if !strings.Contains(string(b), "commit-msg") || strings.Count(string(b), "pre-push") != 1 {
		t.Fatalf("the repository's own hooks ran: %q", b)
	}
}
