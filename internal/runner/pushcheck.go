package runner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/white07S/coordinator-core/scripts"
)

// A branch of a public repository is public the moment it is pushed, so a worker's push there is
// checked on the machine first: git runs the check as the pre-push hook, on the commits being
// pushed (never the working tree). It guards against mistakes; it is no barrier against a
// session that sets out to skip its hooks.

// PushCheck is what a push to a public repository is checked for; a zero field takes its default.
type PushCheck struct {
	// MaxFileBytes: no file added or changed may be larger (default 5 MiB).
	MaxFileBytes int64 `json:"max_file_bytes"`
	// BuildOutput are name patterns (path.Match) refused beside the built-in ones: no added path
	// may have a part, folder or file name, matching one.
	BuildOutput []string `json:"build_output"`
	// DenyListFile is leakscan.py's deny-list; empty: the one the environment or git names.
	DenyListFile string `json:"deny_list_file"`
}

const defaultMaxFileBytes = 5 << 20

// CheckDenyList is the runner's check at start: a deny-list it names must be a regular file it
// can read, or every push to a public repository would be refused later. It is read to the end,
// since a file that opens may still fail to read; its contents are the push check's to judge.
// The error gives the path and which of the two it failed, nothing of or from the file.
func (c PushCheck) CheckDenyList() error {
	if c.DenyListFile == "" {
		return nil
	}
	refused := func(why string) error {
		return fmt.Errorf("push_check.deny_list_file: %s %s", c.DenyListFile, why)
	}
	const unread = "cannot be read"
	// Before the open, which would wait on a named pipe.
	info, err := os.Stat(c.DenyListFile)
	if err != nil {
		return refused(unread)
	}
	if !info.Mode().IsRegular() {
		return refused("is not a regular file")
	}
	f, err := os.Open(c.DenyListFile)
	if err != nil {
		return refused(unread)
	}
	defer f.Close()
	if _, err := io.Copy(io.Discard, f); err != nil {
		return refused(unread)
	}
	return nil
}

// The built-in names are always refused; the runner's file can add to them, not take from them.
// Each kind is matched only where it is build output, so that a source file target.rs passes.
var (
	buildFolders = []string{"target*", "node_modules"}  // against an added path's folders
	buildFiles   = []string{"*.o", "*.rlib", "*.rmeta"} // against its file name
)

// refusedLines is how many findings a refusal lists.
const refusedLines = 40

// PushedRef is one line of a pre-push hook's input.
type PushedRef struct {
	LocalRef, LocalSHA, RemoteRef, RemoteSHA string
}

// pushedFile is a file one of the pushed commits adds or changes.
type pushedFile struct {
	path, blob string
	added      bool
}

// Check refuses the push of refs from the repository at dir to remote (a name or a URL) when the commits it would
// add there hold build output, a file over the size limit or anything leakscan.py refuses. The
// error names what was found. Whatever cannot be checked is refused too.
func (c PushCheck) Check(ctx context.Context, dir, remote string, refs []PushedRef) error {
	// --no-replace-objects: a push sends the real objects, never their replacements.
	git := func(args ...string) (string, error) {
		cmd := exec.CommandContext(ctx, "git", append([]string{"-C", dir, "--no-replace-objects"}, args...)...)
		out, err := cmd.Output()
		if err != nil {
			var exit *exec.ExitError
			if errors.As(err, &exit) {
				return "", fmt.Errorf("git %s: %w: %s", args[0], err, strings.TrimSpace(string(exit.Stderr)))
			}
			return "", fmt.Errorf("git %s: %w", args[0], err)
		}
		return string(out), nil
	}
	var tips []string
	var scan strings.Builder // leakscan.py's list: NUL-separated records
	for _, r := range refs {
		if strings.Trim(r.LocalSHA, "0") == "" {
			continue // a deletion adds nothing
		}
		fmt.Fprintf(&scan, "name\x00%s\x00", r.RemoteRef)
		kind, err := git("cat-file", "-t", r.LocalSHA)
		if err != nil {
			return err
		}
		if strings.TrimSpace(kind) == "tag" { // an annotated tag's message goes too
			fmt.Fprintf(&scan, "object\x00%s\x00%s\x00", r.LocalSHA, r.RemoteRef)
		}
		tips = append(tips, r.LocalSHA+"^{commit}")
	}
	if len(tips) == 0 {
		return nil
	}
	// What the remote has already is public: only the commits it lacks are checked, each against
	// its parent, so a file added and removed again in a later commit is still seen. A merge
	// shows what it adds of its own beyond merging its parents (remerge).
	args := append([]string{"log", "--no-show-signature", "--format=%x01%H %P", "--raw", "--no-abbrev", "--no-renames", "--root",
		"--diff-merges=remerge", "-z"}, tips...)
	known, err := published(ctx, dir, remote, git)
	if err != nil {
		return err
	}
	args = append(args, "--not")
	args = append(args, known...)
	log, err := git(append(args, "--")...)
	if err != nil {
		return err
	}
	var files []pushedFile
	fields := strings.Split(log, "\x00")
	for i := 0; i < len(fields); i++ {
		f := strings.TrimLeft(fields[i], "\n")
		switch {
		case strings.HasPrefix(f, "\x01"):
			ids := strings.Fields(f[1:])
			if len(ids) == 0 {
				return errors.New("git log: a commit without an id")
			}
			if len(ids) > 3 {
				return fmt.Errorf("%.12s merges more than two commits, which cannot be checked: merge one at a time", ids[0])
			}
			fmt.Fprintf(&scan, "commit\x00%s\x00", ids[0])
		case strings.HasPrefix(f, ":"):
			meta := strings.Fields(f[1:]) // old mode, new mode, old id, new id, status
			if len(meta) != 5 || i+1 >= len(fields) {
				return fmt.Errorf("git log: an unreadable change %q", f)
			}
			i++
			if mode := meta[1]; mode != "000000" && mode != "160000" { // deleted, or a submodule's commit
				files = append(files, pushedFile{path: fields[i], blob: meta[3], added: meta[4] == "A" || meta[4] == "T"})
			}
		case f != "":
			return fmt.Errorf("git log: unexpected output %q", f)
		}
	}
	sizes, err := blobSizes(ctx, dir, files)
	if err != nil {
		return err
	}
	var found refusal
	limit := c.MaxFileBytes
	if limit <= 0 {
		limit = defaultMaxFileBytes
	}
	seen := map[pushedFile]bool{}
	for _, f := range files {
		if seen[f] {
			continue
		}
		seen[f] = true
		// The path itself is public too, whatever the file holds.
		fmt.Fprintf(&scan, "name\x00%s\x00", f.path)
		if f.added {
			if at := buildOutput(f.path, c.BuildOutput); at != "" {
				found.add("build output", at)
				continue
			}
		}
		if size := sizes[f.blob]; size > limit {
			found.add(fmt.Sprintf("over the size limit of %d bytes", limit), f.path)
			continue
		}
		fmt.Fprintf(&scan, "object\x00%s\x00%s\x00", f.blob, f.path)
	}
	leaks, err := c.leakscan(ctx, dir, scan.String())
	if err != nil {
		return err
	}
	if len(found.order) == 0 && leaks == "" {
		return nil
	}
	return errors.New(found.String() + leaks)
}

// buildOutput is the start of file up to its first part that is build output, "" with none; extra
// are the configured patterns, which match any part.
func buildOutput(file string, extra []string) string {
	parts := strings.Split(file, "/")
	for i, part := range parts {
		matches := func(p string) bool {
			ok, _ := path.Match(p, part)
			return ok
		}
		builtIn, end := buildFolders, "/"
		if i == len(parts)-1 {
			builtIn, end = buildFiles, ""
		}
		if slices.ContainsFunc(builtIn, matches) || slices.ContainsFunc(extra, matches) {
			return strings.Join(parts[:i+1], "/") + end
		}
	}
	return ""
}

// published are the commits the remote's branches and tags are at now, as the remote says. The
// remote-tracking refs are not used: they stay after a branch is deleted or rewritten there. A
// commit the repository lacks is fetched, so that the history it shares with the push is known.
func published(ctx context.Context, dir, remote string, git func(...string) (string, error)) ([]string, error) {
	listed, err := git("ls-remote", "--heads", "--tags", "--", remote)
	if err != nil {
		return nil, err
	}
	ref := map[string]string{} // a ref of the remote by the object it is at
	for line := range strings.Lines(listed) {
		id, name, ok := strings.Cut(strings.TrimSpace(line), "\t")
		if !ok {
			return nil, fmt.Errorf("git ls-remote: %q", line)
		}
		ref[id] = strings.TrimSuffix(name, "^{}")
	}
	ids := slices.Sorted(maps.Keys(ref))
	commits, missing, err := localCommits(ctx, dir, ids)
	if err != nil || len(missing) == 0 {
		return commits, err
	}
	fetch := []string{"fetch", "-q", "--no-tags", "--no-write-fetch-head", "--", remote}
	for _, id := range missing {
		fetch = append(fetch, ref[id])
	}
	if _, err := git(fetch...); err != nil {
		return nil, err
	}
	// What is still missing (no commit, or a ref that moved meanwhile) excludes nothing.
	commits, _, err = localCommits(ctx, dir, ids)
	return commits, err
}

// localCommits are the commits of ids (a tag's is the commit it names) that the repository has,
// and the ids it has none for.
func localCommits(ctx context.Context, dir string, ids []string) (commits, missing []string, err error) {
	var in strings.Builder
	for _, id := range ids {
		in.WriteString(id + "^{commit}\n")
	}
	cmd := exec.CommandContext(ctx, "git", "-C", dir, "--no-replace-objects", "cat-file", "--batch-check=%(objectname)")
	cmd.Stdin = strings.NewReader(in.String())
	out, err := cmd.Output()
	if err != nil {
		return nil, nil, fmt.Errorf("git cat-file: %w", err)
	}
	lines := strings.Fields(strings.ReplaceAll(string(out), " missing", "-missing"))
	if len(lines) != len(ids) {
		return nil, nil, errors.New("git cat-file: an answer is missing")
	}
	for i, line := range lines {
		if strings.HasSuffix(line, "-missing") {
			missing = append(missing, ids[i])
		} else {
			commits = append(commits, line)
		}
	}
	return commits, missing, nil
}

// refusal is the findings of a push by what and where, each with its number of files.
type refusal struct {
	order []string
	n     map[string]int
}

func (r *refusal) add(what, at string) {
	line := what + ": " + strconv.Quote(at)
	if r.n == nil {
		r.n = map[string]int{}
	}
	if r.n[line] == 0 {
		r.order = append(r.order, line)
	}
	r.n[line]++
}

func (r *refusal) String() string {
	var b strings.Builder
	for i, line := range r.order {
		if i == refusedLines {
			fmt.Fprintf(&b, "and %d more\n", len(r.order)-i)
			break
		}
		b.WriteString(line)
		if n := r.n[line]; n > 1 {
			fmt.Fprintf(&b, " (%d files)", n)
		}
		b.WriteByte('\n')
	}
	return b.String()
}

// blobSizes asks git for every file's size in one call.
func blobSizes(ctx context.Context, dir string, files []pushedFile) (map[string]int64, error) {
	var in strings.Builder
	for _, f := range files {
		in.WriteString(f.blob + "\n")
	}
	cmd := exec.CommandContext(ctx, "git", "-C", dir, "--no-replace-objects", "cat-file", "--batch-check=%(objectname) %(objectsize)")
	cmd.Stdin = strings.NewReader(in.String())
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("git cat-file: %w", err)
	}
	sizes := map[string]int64{}
	for line := range strings.Lines(string(out)) {
		id, size, _ := strings.Cut(strings.TrimSpace(line), " ")
		n, err := strconv.ParseInt(size, 10, 64)
		if err != nil {
			return nil, fmt.Errorf("git cat-file: %q", line)
		}
		sizes[id] = n
	}
	return sizes, nil
}

// leakscan runs the repository's leak scanner over the list: its findings ("" when clean), or an
// error when it could not decide.
func (c PushCheck) leakscan(ctx context.Context, dir, list string) (string, error) {
	f, err := os.CreateTemp("", "coordinator-push-")
	if err != nil {
		return "", err
	}
	defer os.Remove(f.Name())
	_, werr := f.WriteString(list)
	if err := errors.Join(werr, f.Close()); err != nil {
		return "", err
	}
	cmd := exec.CommandContext(ctx, "python3", "-I", "-", "push", f.Name())
	cmd.Dir, cmd.Stdin = dir, strings.NewReader(scripts.Leakscan)
	cmd.Env = append(os.Environ(), "GIT_NO_REPLACE_OBJECTS=1")
	if c.DenyListFile != "" {
		cmd.Env = append(cmd.Env, "DENY_LIST_FILE="+c.DenyListFile)
	}
	var stderr strings.Builder
	cmd.Stderr = &stderr
	err = cmd.Run()
	var exit *exec.ExitError
	switch {
	case err == nil:
		return "", nil
	case errors.As(err, &exit) && exit.ExitCode() == 1:
		return stderr.String(), nil
	}
	return "", fmt.Errorf("the leak scan could not run: %w: %s", err, strings.TrimSpace(stderr.String()))
}

// The hooks a session's git runs in a public repository.

// pushCheckFile holds the runner's PushCheck for the hook, which is a process of its own.
const pushCheckFile = "push-check.json"

// clientHooks are the other hooks git runs on a developer's machine: core.hooksPath replaces the
// whole hooks folder, so each hands on to the repository's own.
var clientHooks = []string{"applypatch-msg", "pre-applypatch", "post-applypatch", "pre-commit", "pre-merge-commit",
	"prepare-commit-msg", "commit-msg", "post-commit", "pre-rebase", "post-checkout", "post-merge", "pre-auto-gc", "post-rewrite"}

// ownHooks sets orig to the repository's own hooks folder: what git says without the settings
// the session's environment adds (among them the folder these scripts are in).
const ownHooks = `#!/bin/sh
# Written by the coordinator's runner; changes are overwritten.
orig=$(env -u GIT_CONFIG_COUNT git rev-parse --git-path hooks) || exit 1
[ "$orig" -ef "$(dirname -- "$0")" ] && orig=/nonexistent
`

// installPushHooks writes the hooks folder for sessions in public repositories under stateDir,
// and returns it. self is the program the pre-push hook calls.
func installPushHooks(stateDir, self string, check PushCheck) (string, error) {
	if self == "" {
		return "", errors.New("no program for the pre-push hook")
	}
	base, err := filepath.Abs(filepath.Join(stateDir, "hooks"))
	if err != nil {
		return "", err
	}
	dir := filepath.Join(base, "git")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	// Each file is put in place whole: a running session's push may be reading it.
	write := func(name, text string, mode os.FileMode) error {
		tmp := name + ".tmp"
		if err := os.WriteFile(tmp, []byte(text), mode); err != nil {
			return err
		}
		return os.Rename(tmp, name)
	}
	b, err := json.Marshal(check)
	if err != nil {
		return "", err
	}
	if err := write(filepath.Join(base, pushCheckFile), string(b), 0o600); err != nil {
		return "", err
	}
	for _, name := range clientHooks {
		if err := write(filepath.Join(dir, name), ownHooks+`[ -x "$orig/`+name+`" ] || exit 0
exec "$orig/`+name+`" "$@"
`, 0o700); err != nil {
			return "", err
		}
	}
	prePush := ownHooks + `refs=$(cat)
printf '%s\n' "$refs" | PUSH_REMOTE="$2" ` + shellQuote(self) + ` runner-hook pre-push ` + shellQuote(stateDir) + ` || exit 1
[ -x "$orig/pre-push" ] || exit 0
printf '%s\n' "$refs" | "$orig/pre-push" "$@"
`
	return dir, write(filepath.Join(dir, "pre-push"), prePush, 0o700)
}

// PrePushHook is the pre-push hook: stdin is git's (a ref per line), remote the URL pushed to,
// dir the repository. Its error is what the session reads when its push is refused.
func PrePushHook(ctx context.Context, stateDir, dir, remote string, stdin io.Reader) error {
	refused := func(err error) error {
		return fmt.Errorf("push refused: what it would make public did not pass the check\n%w\n"+
			"Remove these from the commits that are not pushed yet (rewrite those commits: deleting a file in a "+
			"new commit still publishes it), then push again. Do not skip the hook", err)
	}
	var check PushCheck
	b, err := os.ReadFile(filepath.Join(stateDir, "hooks", pushCheckFile))
	if err != nil {
		return refused(err)
	}
	if err := json.Unmarshal(b, &check); err != nil {
		return refused(err)
	}
	in, err := io.ReadAll(stdin)
	if err != nil {
		return refused(err)
	}
	var refs []PushedRef
	for line := range strings.Lines(string(in)) {
		f := strings.Fields(line)
		if len(f) == 0 {
			continue
		}
		if len(f) != 4 {
			return refused(fmt.Errorf("unreadable hook input %q", line))
		}
		refs = append(refs, PushedRef{LocalRef: f[0], LocalSHA: f[1], RemoteRef: f[2], RemoteSHA: f[3]})
	}
	if err := check.Check(ctx, dir, remote, refs); err != nil {
		return refused(err)
	}
	return nil
}
