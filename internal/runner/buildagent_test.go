package runner

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func testAgent(t *testing.T) BuildAgent {
	t.Helper()
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	a, err := BuildAgent{Root: filepath.Join(t.TempDir(), "builds"), Home: home, Slots: 2,
		MaxBytes: 10 << 30, Keep: time.Hour}.prepare()
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func needBuildTools(t *testing.T, tools ...string) {
	t.Helper()
	for _, tool := range tools {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("skipping %s because %s is not installed", t.Name(), tool)
		}
	}
}

// needSandbox skips a test where no job can run.
func needSandbox(t *testing.T) {
	t.Helper()
	needBuildTools(t, "rsync", "go")
	checkSandbox(t, t.TempDir(), t.TempDir())
}

func checkSandbox(t *testing.T, home, wt string) {
	t.Helper()
	probe, ok := Sandboxed(home, wt, "", "", []string{"true"})
	if !ok {
		t.Skipf("skipping %s because bubblewrap is not installed", t.Name())
	}
	if err := exec.Command(probe[0], probe[1:]...).Run(); err != nil {
		t.Skipf("skipping %s because bubblewrap cannot run here (%v)", t.Name(), err)
	}
}

type buildClient struct {
	t    *testing.T
	in   *io.PipeWriter
	out  *json.Decoder
	done chan error
}

func startBuild(t *testing.T, a BuildAgent, q BuildRequest) *buildClient {
	t.Helper()
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	c := &buildClient{t: t, in: inW, out: json.NewDecoder(outR), done: make(chan error, 1)}
	go func() {
		err := a.Serve(context.Background(), inR, outW)
		outW.Close()
		c.done <- err
	}()
	t.Cleanup(func() {
		inW.Close()
		outR.Close()
		<-c.done
	})
	c.send(q)
	return c
}

func (c *buildClient) send(v any) {
	c.t.Helper()
	if err := json.NewEncoder(c.in).Encode(v); err != nil {
		c.t.Fatal(err)
	}
}

func (c *buildClient) read() BuildMessage {
	c.t.Helper()
	var m BuildMessage
	if err := c.out.Decode(&m); err != nil {
		c.t.Fatalf("no message: %v", err)
	}
	return m
}

func (c *buildClient) expect(kind string) BuildMessage {
	c.t.Helper()
	m := c.read()
	if m.Type != kind {
		c.t.Fatalf("got %q (%s %s), want %q", m.Type, m.Error, m.Data, kind)
	}
	return m
}

// finish reads the output until the exit.
func (c *buildClient) finish() (output string, code int) {
	c.t.Helper()
	for {
		m := c.read()
		switch m.Type {
		case "output":
			output += string(m.Data)
		case "exit":
			return output, *m.Exit
		default:
			c.t.Fatalf("got %q: %s", m.Type, m.Error)
		}
	}
}

func put(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func exists(path string) bool { _, err := os.Lstat(path); return err == nil }

func runArgs(job string, args ...string) BuildRequest {
	return BuildRequest{Op: BuildRun, Job: job, Args: args}
}

func TestBuildAgentSlotsAndJobLocks(t *testing.T) {
	needSandbox(t)
	a := testAgent(t)
	a.Slots = 1
	first := startBuild(t, a, runArgs("one", "go", "build"))
	first.expect("ready")
	startBuild(t, a, runArgs("two", "go", "build")).expect("busy") // no slot
	more := a
	more.Slots = 2
	startBuild(t, more, runArgs("one", "go", "build")).expect("busy")          // the job is held
	startBuild(t, a, BuildRequest{Op: BuildRemove, Job: "one"}).expect("busy") // also for removal
	first.in.Close()
	if err := <-first.done; err != nil {
		t.Fatal(err)
	}
	first.done <- nil
	startBuild(t, a, runArgs("two", "go", "build")).expect("ready")
	startBuild(t, a, BuildRequest{Op: BuildRemove, Job: "one"}).expect("removed")
	if j := a.job("one"); exists(j.own) || exists(j.copied) || exists(a.lockFile("one")) {
		t.Error("the removed job's folders are still there")
	}
}

func TestBuildAgentRefusesRequests(t *testing.T) {
	a := testAgent(t)
	for name, q := range map[string]BuildRequest{
		"a path as job":    runArgs("../x", "go", "build"),
		"no job":           runArgs("", "go", "build"),
		"another command":  runArgs("j", "sh", "-c", "true"),
		"no command":       runArgs("j"),
		"unknown op":       {Op: "shell", Job: "j"},
		"outside the tree": {Op: BuildRun, Job: "j", Args: []string{"go"}, Out: []string{"../x"}},
		"absolute":         {Op: BuildRun, Job: "j", Args: []string{"go"}, Out: []string{"/etc/hosts"}},
		"git":              {Op: BuildRun, Job: "j", Args: []string{"go"}, Out: []string{"a/.git/config"}},
		"review folder":    {Op: BuildRun, Job: "j", Args: []string{"go"}, Out: []string{".coordinator-review-1/x"}},
		"worker folder":    {Op: BuildRun, Job: "j", Args: []string{"go"}, Out: []string{".coordinator-worker/x"}},
	} {
		if m := startBuild(t, a, q).expect("error"); m.Error == "" {
			t.Errorf("%s: no reason", name)
		}
	}
}

func TestBuildAgentRunsACommand(t *testing.T) {
	needSandbox(t)
	a := testAgent(t)
	other := a.job("other")
	put(t, filepath.Join(other.tree, "private"), "x")
	q := runArgs("j", "go", "run", ".")
	q.Out = []string{"made/file", "linked", "dir/hosts", "missing"}
	j := a.job("j")
	put(t, j.result, `{"exit":0}`) // an earlier command's
	c := startBuild(t, a, q)
	c.expect("ready")
	if exists(j.result) {
		t.Fatal("the earlier result is still there")
	}
	put(t, filepath.Join(j.in, "go.mod"), "module example.com/p\n\ngo 1.22\n")
	put(t, filepath.Join(j.in, "main.go"), `package main

import (
	"fmt"
	"os"
)

func main() {
	_, err := os.Stat(`+"`"+filepath.Join(other.tree, "private")+"`"+`)
	fmt.Println("other job hidden:", err != nil)
	err = os.WriteFile(os.Getenv("GOMODCACHE")+"/written", nil, 0o600)
	fmt.Println("dependencies read-only:", err != nil)
	fmt.Fprintln(os.Stderr, "to stderr")
	os.Mkdir("made", 0o700)
	os.WriteFile("made/file", []byte("made"), 0o600)
	os.Symlink("/etc/hosts", "linked")
	os.Symlink("/etc", "dir")
	os.Exit(3)
}
`)
	c.send(BuildStep{Step: "toolchain"})
	report := c.expect("toolchain").Toolchain
	if !strings.HasPrefix(report["go version"], "go version go") || report["go env GOOS GOARCH"] == "" {
		t.Fatalf("report: %v", report)
	}
	c.send(BuildStep{Step: "run"})
	output, code := c.finish()
	// `go run` itself exits 1 and names the program's status.
	if code != 1 || !strings.Contains(output, "other job hidden: true") ||
		!strings.Contains(output, "dependencies read-only: true") || !strings.Contains(output, "to stderr") ||
		!strings.Contains(output, "exit status 3") {
		t.Fatalf("exit %d, output %s", code, output)
	}
	var result BuildResult
	b, err := os.ReadFile(j.result)
	if err != nil || json.Unmarshal(b, &result) != nil || result.Exit != code {
		t.Fatalf("result file: %s, %v", b, err)
	}
	if b, err := os.ReadFile(filepath.Join(j.out, "made/file")); err != nil || string(b) != "made" {
		t.Fatalf("returned file: %q, %v", b, err)
	}
	for _, p := range []string{"linked", "dir", "missing"} {
		if exists(filepath.Join(j.out, p)) {
			t.Errorf("%s was returned", p)
		}
	}
}

func TestBuildAgentRunsInTheFolder(t *testing.T) {
	needSandbox(t)
	a := testAgent(t)
	j, outside := a.job("j"), t.TempDir()
	begin := func(dir string) *buildClient {
		t.Helper()
		q := runArgs("j", "go", "run", ".")
		q.Dir = dir
		c := startBuild(t, a, q)
		c.expect("ready")
		put(t, filepath.Join(j.in, "api", "go.mod"), "module example.com/p\n\ngo 1.22\n")
		put(t, filepath.Join(j.in, "api", "main.go"), "package main\n\nimport (\n\t\"fmt\"\n\t\"os\"\n)\n\nfunc main() {\n\tdir, _ := os.Getwd()\n\tfmt.Println(dir)\n}\n")
		// The copy stores a link in its munged form.
		for name, target := range map[string]string{"link": "api", "out": outside} {
			p := filepath.Join(j.in, name)
			if err := os.Symlink("/rsyncd-munged/"+target, p); err != nil && !errors.Is(err, os.ErrExist) {
				t.Fatal(err)
			}
		}
		c.send(BuildStep{Step: "toolchain"})
		return c
	}
	c := begin("api")
	c.expect("toolchain")
	c.send(BuildStep{Step: "run"})
	if output, code := c.finish(); code != 0 || !strings.HasSuffix(strings.TrimSpace(output), filepath.Join(j.tree, "api")) {
		t.Fatalf("exit %d, output %s", code, output)
	}
	<-c.done
	c.done <- nil
	for _, dir := range []string{"link", "out", "link/..", "..", "../j", outside, "api/", "./api", "api/main.go", "missing"} {
		c := begin(dir)
		// Any other answer leaves the agent waiting for the next step: stop here.
		if m := c.read(); m.Type != "folder" {
			t.Fatalf("%q: got %q %s", dir, m.Type, m.Error)
		}
		c.in.Close()
		<-c.done
		c.done <- nil
	}
}

func TestBuildAgentRefusesAnUnclearFolder(t *testing.T) {
	for _, dir := range []string{`"dir":null`, `"dir":"api","dir":"web"`, `"dir":"","Dir":"api"`, `"dir":null,"dir":"api"`} {
		a := testAgent(t)
		var out bytes.Buffer
		err := a.Serve(t.Context(), strings.NewReader(`{"op":"run","job":"j","args":["go","build"],`+dir+`}`), &out)
		if err == nil || !strings.Contains(out.String(), "dir must be a string, given once") {
			t.Errorf("%s: got %v %s", dir, err, out.String())
		}
		if taken, _ := filepath.Glob(filepath.Join(a.Root, "*", "*.lock")); len(taken) != 0 || exists(a.job("j").own) {
			t.Errorf("%s: the request was taken up", dir)
		}
	}
}

func TestBuildAgentEndsTheSandboxWhenTheClientGoes(t *testing.T) {
	needSandbox(t)
	a := testAgent(t)
	c := startBuild(t, a, runArgs("j", "go", "run", "."))
	c.expect("ready")
	j := a.job("j")
	put(t, filepath.Join(j.in, "go.mod"), "module example.com/p\n\ngo 1.22\n")
	put(t, filepath.Join(j.in, "main.go"), "package main\n\nimport (\n\t\"fmt\"\n\t\"time\"\n)\n\nfunc main() {\n\tfmt.Println(\"up\")\n\ttime.Sleep(time.Hour)\n}\n")
	c.send(BuildStep{Step: "toolchain"})
	c.expect("toolchain")
	c.send(BuildStep{Step: "run"})
	c.expect("output")
	c.in.Close()
	c.expect("error")
	select {
	case err := <-c.done:
		c.done <- err
		if err == nil {
			t.Error("an ended job is not an error")
		}
	case <-time.After(30 * time.Second):
		t.Fatal("the command runs on")
	}
	if exists(j.result) {
		t.Error("an ended job has a result file")
	}
}

func TestBuildAgentFollowsNoLinkLeftInTheCache(t *testing.T) {
	needBuildTools(t, "bwrap")
	a := testAgent(t)
	j, outside := a.job("j"), t.TempDir()
	put(t, filepath.Join(outside, "keep"), "x")
	if err := os.MkdirAll(j.cache, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"go-build", "target", "cargo-home", "tmp"} {
		if err := os.Symlink(outside, filepath.Join(j.cache, name)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := a.command(context.Background(), j, "", []string{"go"}); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"go-build", "target", "cargo-home", "tmp"} {
		if info, err := os.Lstat(filepath.Join(j.cache, name)); err != nil || !info.IsDir() {
			t.Errorf("%s: %v, %v", name, info, err)
		}
	}
	if !exists(filepath.Join(outside, "keep")) {
		t.Error("a link's target was removed")
	}
}

func TestToolchain(t *testing.T) {
	var ran []string
	run := func(args []string) (string, error) {
		ran = append(ran, strings.Join(args, " "))
		return args[0] + " 1.0\n", nil
	}
	for word, want := range map[string][]string{
		"go":    {"go version", "go env GOOS GOARCH"},
		"cargo": {"cargo -V", "rustc -vV"},
		"just":  {"go version", "go env GOOS GOARCH", "cargo -V", "rustc -vV", "just --version"},
	} {
		ran = nil
		report, err := Toolchain(word, run)
		if err != nil || !slices.Equal(ran, want) || len(report) != len(want) || report[want[0]] != strings.Fields(want[0])[0]+" 1.0" {
			t.Errorf("%s: ran %v, report %v, %v", word, ran, report, err)
		}
	}
	if _, err := Toolchain("npm", run); err == nil {
		t.Error("npm has no toolchain report")
	}
	missing := errors.New("not found")
	if _, err := Toolchain("cargo", func([]string) (string, error) { return "", missing }); !errors.Is(err, missing) {
		t.Errorf("a missing tool: %v", err)
	}
}

// folder gives a job a cache of size bytes, last used age ago.
func folder(t *testing.T, a BuildAgent, name string, size int, age time.Duration) jobDirs {
	t.Helper()
	j := a.job(name)
	put(t, filepath.Join(j.cache, "data"), strings.Repeat("x", size))
	put(t, a.lockFile(name), "")
	then := time.Now().Add(-age)
	if err := os.Chtimes(a.lockFile(name), then, then); err != nil {
		t.Fatal(err)
	}
	return j
}

func TestBuildAgentDiskLimit(t *testing.T) {
	a := testAgent(t)
	const size = 1 << 20
	oldest := folder(t, a, "oldest", size, 3*time.Hour)
	held := folder(t, a, "held", size, 4*time.Hour)
	newer := folder(t, a, "newer", size, 2*time.Hour)
	own := folder(t, a, "own", size, 5*time.Hour)
	unlock, ok, err := TryLock(a.lockFile("held"))
	if err != nil || !ok {
		t.Fatal(ok, err)
	}
	defer unlock()
	used, _, err := diskUse(a.Root)
	if err != nil {
		t.Fatal(err)
	}
	room := func(max int64) bool {
		t.Helper()
		a.MaxBytes = max
		fits, err := a.makeRoom("own")
		if err != nil {
			t.Fatal(err)
		}
		return fits
	}
	if !room(used) || !exists(oldest.own) {
		t.Fatal("within the limit nothing is removed")
	}
	if !room(used-size/2) || exists(oldest.own) || !exists(held.own) || !exists(newer.own) || !exists(own.own) {
		t.Fatal("over the limit, the idle folder used longest ago goes first, and only it")
	}
	if !room(used-size*5/2) || exists(newer.own) || exists(own.own) || !exists(held.own) {
		t.Fatal("the job's own folder goes last, a held one never")
	}
	if room(size / 2) {
		t.Fatal("a held folder over the limit is full")
	}
}

// A job can close a folder to the agent; what it holds counts all the same.
func TestBuildAgentDiskLimitCountsClosedFolders(t *testing.T) {
	a := testAgent(t)
	const size = 1 << 20
	idle := folder(t, a, "idle", size, 2*time.Hour)
	if err := os.Chmod(idle.cache, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(idle.cache, 0o700) })
	a.MaxBytes = size / 2
	fits, err := a.makeRoom("own")
	if err != nil || !fits || exists(idle.own) {
		t.Fatalf("fits %v, left %v, %v: a closed folder was not counted", fits, exists(idle.own), err)
	}
}

// What a running job has closed cannot be measured, so no further job is let in.
func TestBuildAgentDiskLimitRunningClosedFolder(t *testing.T) {
	a := testAgent(t)
	const size = 1 << 20
	idle := folder(t, a, "idle", 1, 2*time.Hour)
	held := folder(t, a, "held", size, 3*time.Hour)
	if err := os.Chmod(held.cache, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(held.cache, 0o700) })
	unlock, ok, err := TryLock(a.lockFile("held"))
	if err != nil || !ok {
		t.Fatal(ok, err)
	}
	defer unlock()
	a.MaxBytes = size / 2
	fits, err := a.makeRoom("own")
	if err != nil || fits || !exists(idle.own) {
		t.Fatalf("fits %v, idle left %v, %v: want full, nothing removed", fits, exists(idle.own), err)
	}
	if info, err := os.Stat(held.cache); err != nil || info.Mode().Perm() != 0 {
		t.Errorf("a running job's folder was opened: %v, %v", info, err)
	}
}

func TestBuildAgentFull(t *testing.T) {
	needSandbox(t)
	a := testAgent(t)
	put(t, filepath.Join(a.modules("go"), "big"), strings.Repeat("x", 1<<20))
	a.MaxBytes = 1 << 19
	startBuild(t, a, runArgs("j", "go", "build")).expect("full")
}

func TestBuildAgentExpiry(t *testing.T) {
	a := testAgent(t)
	old := folder(t, a, "old", 1, 2*time.Hour)
	held := folder(t, a, "held", 1, 2*time.Hour)
	fresh := folder(t, a, "fresh", 1, time.Minute)
	own := folder(t, a, "own", 1, 2*time.Hour)
	// Only a copy reached this one, and it has no lock file.
	copied := a.job("copied")
	put(t, filepath.Join(copied.in, "f"), "x")
	then := time.Now().Add(-2 * time.Hour)
	if err := os.Chtimes(copied.copied, then, then); err != nil {
		t.Fatal(err)
	}
	// A folder a job left read-only goes too.
	put(t, filepath.Join(old.tree, "ro", "f"), "x")
	if err := os.Chmod(filepath.Join(old.tree, "ro"), 0o500); err != nil {
		t.Fatal(err)
	}
	unlock, ok, err := TryLock(a.lockFile("held"))
	if err != nil || !ok {
		t.Fatal(ok, err)
	}
	defer unlock()
	if err := a.expire("own"); err != nil {
		t.Fatal(err)
	}
	if exists(old.own) || exists(a.lockFile("old")) || exists(copied.copied) || exists(own.own) {
		t.Error("unused folders are left")
	}
	if !exists(held.own) || !exists(fresh.own) || !exists(a.lockFile("own")) {
		t.Error("a held job, a fresh one or the caller's lock went")
	}
}
