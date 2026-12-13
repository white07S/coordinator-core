package runner

// The build host's side of the optional build host (DESIGN, "Build host"): one process per job,
// started over SSH, which talks JSON on its input and output.
//
//	client: BuildRequest
//	agent:  ready (the locks are held), or busy, full or error
//	client: copies the tree into copy/jobs/<job>/in, then BuildStep "toolchain"
//	agent:  toolchain, folder (the request's dir is not a folder of the tree), or error
//	client: BuildStep "run" (or closes its end: the command runs elsewhere)
//	agent:  output..., then exit, or error when the host failed
//
// Under the root: copy/ is what the client's copies reach (jobs/<job>/{in,out,result.json} and
// modules/{go,cargo}); jobs/<job>/{tree,cache} is only the agent's and its jobs'; locks/ holds
// the slot and job locks, a job's lock file also saying when the job was last used.

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"
)

// BuildRequest is a client's first message.
type BuildRequest struct {
	Op   string   `json:"op"`             // BuildRun or BuildRemove
	Job  string   `json:"job"`            // the worktree's name
	Args []string `json:"args,omitempty"` // the command, run in the tree with no shell
	Dir  string   `json:"dir,omitempty"`  // the folder of the tree it runs in; "" is the root
	Out  []string `json:"out,omitempty"`  // files of the tree to return, relative to it
}

// The operations of a BuildRequest.
const (
	BuildRun    = "run"
	BuildRemove = "remove" // remove the job's folders
)

// BuildStep is what a client sends after its request was answered "ready".
type BuildStep struct {
	Step string `json:"step"` // "toolchain", then "run"
}

// BuildMessage is one message of the agent's.
type BuildMessage struct {
	Type      string            `json:"type"`                // ready, busy, full, removed, folder, toolchain, output, exit or error
	Stream    string            `json:"stream,omitempty"`    // output: stdout or stderr
	Data      []byte            `json:"data,omitempty"`      // output
	Exit      *int              `json:"exit,omitempty"`      // exit
	Toolchain map[string]string `json:"toolchain,omitempty"` // toolchain
	Error     string            `json:"error,omitempty"`     // error
}

// BuildResult is copy/jobs/<job>/result.json, written when a command has ended and the files it
// was asked for are in out/. Without it the host failed, whatever else was seen.
type BuildResult struct {
	Exit int `json:"exit"`
}

// BuildAgent is the host's configuration.
type BuildAgent struct {
	Root     string        // the agent's folder
	Home     string        // the account's home, where the toolchains are
	Slots    int           // jobs at once
	MaxBytes int64         // the disk the root may use before a job starts
	Keep     time.Duration // a job's folders unused this long are removed
}

var jobName = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9._-]{0,199}$`)

// check refuses a request that could leave the job's folders.
func (q BuildRequest) check() error {
	if !jobName.MatchString(q.Job) {
		return fmt.Errorf("bad job name %q", q.Job)
	}
	switch q.Op {
	case BuildRemove:
		return nil
	case BuildRun:
	default:
		return fmt.Errorf("unknown operation %q", q.Op)
	}
	if len(q.Args) == 0 || toolchainCommands[q.Args[0]] == nil {
		return errors.New("unsupported command: its first word is go, cargo or just")
	}
	for _, p := range q.Out {
		if !filepath.IsLocal(p) || privateBuildPath(p) || filepath.Clean(p) == "." {
			return fmt.Errorf("%q cannot be returned: a relative path inside the tree, not in .git or a session's private folder", p)
		}
	}
	return nil
}

func privateBuildPath(p string) bool {
	return slices.ContainsFunc(strings.Split(filepath.ToSlash(p), "/"), func(part string) bool {
		return part == ".git" || part == workerDir || strings.HasPrefix(part, reviewDirPrefix)
	})
}

// jobDirs are one job's folders.
type jobDirs struct{ own, copied, in, out, result, tree, cache string }

func (a BuildAgent) job(name string) jobDirs {
	own, copied := filepath.Join(a.Root, "jobs", name), filepath.Join(a.Root, "copy", "jobs", name)
	return jobDirs{own: own, copied: copied,
		in: filepath.Join(copied, "in"), out: filepath.Join(copied, "out"), result: filepath.Join(copied, "result.json"),
		tree: filepath.Join(own, "tree"), cache: filepath.Join(own, "cache")}
}

func (a BuildAgent) lockFile(name string) string {
	return filepath.Join(a.Root, "locks", "job-"+name+".lock")
}

func (a BuildAgent) modules(tool string) string {
	return filepath.Join(a.Root, "copy", "modules", tool)
}

// Serve handles one client: one request, read from in, answered on out. A closed input ends the
// job and its sandbox. An error means the client was not served; it has been told, if it could be.
func (a BuildAgent) Serve(ctx context.Context, in io.Reader, out io.Writer) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	w := &buildWriter{enc: json.NewEncoder(out), broken: cancel}
	dec := json.NewDecoder(in)
	dec.DisallowUnknownFields()
	q, err := decodeRequest(dec)
	if err != nil {
		err = fmt.Errorf("the request: %w", err)
	} else {
		steps := make(chan string)
		go func() {
			defer cancel() // the client is gone
			defer close(steps)
			for {
				var s BuildStep
				if dec.Decode(&s) != nil {
					return
				}
				select {
				case steps <- s.Step:
				case <-ctx.Done():
					return
				}
			}
		}()
		err = a.serve(ctx, q, steps, w)
	}
	if err != nil {
		w.send(BuildMessage{Type: "error", Error: err.Error()})
	}
	return err
}

// decodeRequest reads the client's request. Its dir, when given, is one string: null or a
// second value would leave unclear where the command is meant to run.
func decodeRequest(dec *json.Decoder) (BuildRequest, error) {
	var q struct {
		BuildRequest
		Dir onceString `json:"dir"` // hides BuildRequest.Dir while decoding
	}
	err := dec.Decode(&q)
	q.BuildRequest.Dir = q.Dir.value
	return q.BuildRequest, err
}

type onceString struct {
	value string
	given bool
}

func (s *onceString) UnmarshalJSON(data []byte) error {
	if s.given || string(data) == "null" {
		return errors.New("dir must be a string, given once")
	}
	s.given = true
	return json.Unmarshal(data, &s.value)
}

func (a BuildAgent) serve(ctx context.Context, q BuildRequest, steps <-chan string, w *buildWriter) error {
	if err := q.check(); err != nil {
		return err
	}
	var err error
	if a, err = a.prepare(); err != nil {
		return err
	}
	var unlockSlot func()
	if q.Op == BuildRun {
		if _, err := exec.LookPath("bwrap"); err != nil {
			return errors.New("no sandbox on this host: bubblewrap is not installed")
		}
		for i := 0; i < a.Slots && unlockSlot == nil; i++ {
			unlock, ok, err := TryLock(filepath.Join(a.Root, "locks", fmt.Sprintf("slot-%d.lock", i)))
			if err != nil {
				return err
			}
			if ok {
				unlockSlot = unlock
			}
		}
		if unlockSlot == nil {
			w.send(BuildMessage{Type: "busy"})
			return nil
		}
		defer unlockSlot()
	}
	unlock, ok, err := TryLock(a.lockFile(q.Job))
	if err != nil {
		return err
	}
	if !ok {
		w.send(BuildMessage{Type: "busy"})
		return nil
	}
	defer unlock()
	if q.Op == BuildRemove {
		if err := a.removeJob(q.Job); err != nil {
			return err
		}
		w.send(BuildMessage{Type: "removed"})
		return nil
	}
	return a.run(ctx, q, steps, w)
}

// prepare makes the root's folders and returns the agent with the root's real path, which is the
// one the sandbox hides.
func (a BuildAgent) prepare() (BuildAgent, error) {
	for _, dir := range []string{"locks", "jobs", "copy/jobs", "copy/modules/go", "copy/modules/cargo"} {
		if err := os.MkdirAll(filepath.Join(a.Root, dir), 0o700); err != nil {
			return a, err
		}
	}
	root, err := filepath.Abs(a.Root)
	if err != nil {
		return a, err
	}
	if a.Root, err = filepath.EvalSymlinks(root); err != nil {
		return a, err
	}
	home, err := filepath.EvalSymlinks(a.Home)
	if err != nil {
		return a, err
	}
	if rel, err := filepath.Rel(a.Root, home); err != nil || filepath.IsLocal(rel) {
		return a, fmt.Errorf("the root %s holds the home folder: give the agent a folder of its own", a.Root)
	}
	return a, nil
}

// run is a job whose locks are held: room is made, the client copies, the toolchain is
// reported, and the command runs.
func (a BuildAgent) run(ctx context.Context, q BuildRequest, steps <-chan string, w *buildWriter) error {
	if err := a.expire(q.Job); err != nil {
		return err
	}
	fits, err := a.makeRoom(q.Job)
	if err != nil {
		return err
	}
	if !fits {
		w.send(BuildMessage{Type: "full"})
		return nil
	}
	j := a.job(q.Job)
	// The last command's results never pass for this one's.
	for _, p := range []string{j.out, j.result} {
		if err := removeTree(p); err != nil {
			return err
		}
	}
	for _, dir := range []string{j.in, j.out, j.own} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return err
		}
	}
	touch := func() error { now := time.Now(); return os.Chtimes(a.lockFile(q.Job), now, now) }
	if err := touch(); err != nil {
		return err
	}
	defer func() { _ = touch() }()
	w.send(BuildMessage{Type: "ready"})

	// next waits for the client's step; false when the client is gone.
	next := func(want string) (bool, error) {
		select {
		case <-ctx.Done():
			return false, nil
		case got, open := <-steps:
			if !open {
				return false, nil
			}
			if got != want {
				return false, fmt.Errorf("expected the step %q, got %q", want, got)
			}
			return true, nil
		}
	}
	if ok, err := next("toolchain"); !ok {
		return err
	}
	// The tree is made anew from what was copied; the links the copy stored harmlessly are
	// restored, and the file times kept, so an unchanged file builds nothing again.
	if err := removeTree(j.tree); err != nil {
		return err
	}
	if _, err := Exec(ctx, nil, "rsync", "-a", "--munge-links", j.in+"/", j.tree+"/"); err != nil {
		return fmt.Errorf("the tree: %w", err)
	}
	if q.Dir != "" {
		tree, err := os.OpenRoot(j.tree)
		if err != nil {
			return err
		}
		ok := buildFolder(tree, q.Dir)
		tree.Close()
		if !ok {
			w.send(BuildMessage{Type: "folder"})
			return nil
		}
	}
	report, err := Toolchain(q.Args[0], func(args []string) (string, error) {
		cmd, err := a.command(ctx, j, q.Dir, args)
		if err != nil {
			return "", err
		}
		b, err := cmd.Output()
		return string(b), err
	})
	if err != nil {
		return fmt.Errorf("the toolchain: %w", err)
	}
	w.send(BuildMessage{Type: "toolchain", Toolchain: report})
	if ok, err := next("run"); !ok {
		return err
	}
	cmd, err := a.command(ctx, j, q.Dir, q.Args)
	if err != nil {
		return err
	}
	cmd.Stdout, cmd.Stderr = w.stream("stdout"), w.stream("stderr")
	err = cmd.Run()
	if ctx.Err() != nil {
		return fmt.Errorf("the job was ended: %w", ctx.Err())
	}
	code := 0
	var exit *exec.ExitError
	switch {
	case errors.As(err, &exit):
		// bubblewrap reports a command killed by SIGKILL (a host out of memory) as 128+9.
		if code = exit.ExitCode(); code < 0 || code == 128+int(syscall.SIGKILL) {
			return fmt.Errorf("the command was killed: %w", err)
		}
	case err != nil:
		return err
	}
	if err := returnFiles(j.tree, j.out, q.Out); err != nil {
		return fmt.Errorf("the files to return: %w", err)
	}
	if err := writeResult(j.result, BuildResult{Exit: code}); err != nil {
		return fmt.Errorf("the result file: %w", err)
	}
	w.send(BuildMessage{Type: "exit", Exit: &code})
	return nil
}

// command wraps args in the job's sandbox: Sandboxed, with the rest of the root hidden, the
// job's tree and cache writable, and the copied dependencies read-only. It starts in the tree's
// folder dir.
func (a BuildAgent) command(ctx context.Context, j jobDirs, dir string, args []string) (*exec.Cmd, error) {
	goCache, target := filepath.Join(j.cache, "go-build"), filepath.Join(j.cache, "target")
	goTmp, cargoHome := filepath.Join(j.cache, "tmp"), filepath.Join(j.cache, "cargo-home")
	registry := filepath.Join(cargoHome, "registry")
	// An earlier job wrote in the cache, and may have left a link where a folder is mounted:
	// binding it would make its target writable. These start empty or are checked.
	for _, p := range []string{goTmp, cargoHome} {
		if err := removeTree(p); err != nil {
			return nil, err
		}
	}
	for _, dir := range []string{j.cache, goCache, target, goTmp, cargoHome, registry} {
		if info, err := os.Lstat(dir); err == nil && !info.IsDir() {
			if err := os.Remove(dir); err != nil {
				return nil, err
			}
		}
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return nil, err
		}
	}
	wrapped, ok := sandboxed(a.Home, j.tree, goCache, target, args, sandboxExtra{
		hide:     a.Root,
		dir:      dir,
		writable: j.cache,
		readOnly: [][2]string{
			{a.modules("go"), a.modules("go")},
			{a.modules("cargo"), registry},
		},
		env: [][2]string{{"GOMODCACHE", a.modules("go")}, {"GOPROXY", "off"}, {"GOTMPDIR", goTmp}, {"CARGO_HOME", cargoHome}},
	})
	if !ok {
		return nil, errors.New("no sandbox on this host: bubblewrap is not installed")
	}
	cmd := exec.CommandContext(ctx, wrapped[0], wrapped[1:]...)
	cmd.Dir, cmd.WaitDelay = j.tree, 5*time.Second
	return cmd, nil
}

// buildFile checks every parent. Even a link within the tree could lead into
// a private folder. The last component may itself be a link in a source tree.
func buildFile(tree *os.Root, name string) (fs.FileInfo, error) {
	parts := strings.Split(name, string(filepath.Separator))
	for i := 1; i < len(parts); i++ {
		info, err := tree.Lstat(filepath.Join(parts[:i]...))
		if err != nil {
			return nil, err
		}
		if !info.IsDir() {
			return nil, fs.ErrInvalid
		}
	}
	return tree.Lstat(name)
}

// buildFolder reports whether name is a clean relative path to a folder of the tree, with no
// link on the way.
func buildFolder(tree *os.Root, name string) bool {
	if name != filepath.Clean(name) || !filepath.IsLocal(name) {
		return false
	}
	info, err := buildFile(tree, name)
	return err == nil && info.IsDir()
}

// returnFiles copies only requested regular files. Both the agent collecting
// outputs and the client installing them refuse links on either side.
func returnFiles(from, to string, paths []string) error {
	if len(paths) == 0 {
		return nil
	}
	src, err := os.OpenRoot(from)
	if err != nil {
		return err
	}
	defer src.Close()
	dst, err := os.OpenRoot(to)
	if err != nil {
		return err
	}
	defer dst.Close()
	for _, p := range paths {
		p = filepath.Clean(p)
		info, err := buildFile(src, p)
		if err != nil || !info.Mode().IsRegular() {
			continue
		}
		old, err := buildFile(dst, p)
		if !errors.Is(err, fs.ErrNotExist) && (err != nil || !old.Mode().IsRegular()) {
			continue
		}
		if err := copyFile(src, dst, p, info.Mode().Perm(), io.Discard); err != nil {
			return err
		}
	}
	return nil
}

// Replace instead of truncating: a file in the destination may have other links.
func copyFile(src, dst *os.Root, name string, mode fs.FileMode, digest io.Writer) error {
	in, err := src.Open(name)
	if err != nil {
		return err
	}
	defer in.Close()
	dir := filepath.Dir(name)
	if err := dst.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	tmp := filepath.Join(dir, ".build-"+rand.Text())
	out, err := dst.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode|0o600)
	if err != nil {
		return err
	}
	defer dst.Remove(tmp)
	_, err = io.Copy(io.MultiWriter(out, digest), in)
	if err = errors.Join(err, out.Close()); err != nil {
		return err
	}
	return dst.Rename(tmp, name)
}

// writeResult writes the result file whole or not at all.
func writeResult(path string, r BuildResult) error {
	if err := writeJSON(path+".tmp", r); err != nil {
		return err
	}
	return os.Rename(path+".tmp", path)
}

// buildWriter sends the agent's messages, one at a time.
type buildWriter struct {
	mu     sync.Mutex
	enc    *json.Encoder
	broken func() // the client cannot be written to
}

func (w *buildWriter) send(m BuildMessage) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.enc.Encode(m) != nil {
		w.broken()
	}
}

func (w *buildWriter) stream(name string) io.Writer {
	return writerFunc(func(p []byte) (int, error) {
		w.send(BuildMessage{Type: "output", Stream: name, Data: p})
		return len(p), nil
	})
}

type writerFunc func([]byte) (int, error)

func (f writerFunc) Write(p []byte) (int, error) { return f(p) }
