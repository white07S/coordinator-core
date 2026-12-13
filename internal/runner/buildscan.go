package runner

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"unicode/utf8"
)

func credentialName(path string) bool {
	name := filepath.Base(path)
	switch name {
	case ".env", ".netrc", ".npmrc", ".pypirc", ".git-credentials", "credentials.json", "credentials.toml", "id_rsa", "id_ecdsa", "id_ed25519":
		return true
	}
	switch filepath.Ext(name) {
	case ".pem", ".key", ".p12", ".pfx":
		return true
	case ".example", ".sample", ".template":
		return false
	}
	return strings.HasPrefix(name, ".env.")
}

// stageBuild makes an isolated snapshot. Only the snapshot goes to rsync.
// Changed regular files have a second name under scan/files so gitleaks
// sees their original paths without reading unchanged content again.
func stageBuild(ctx context.Context, root, dir, cache string, q BuildRequest) string {
	const unknown = "secret: a file name"
	ls := exec.CommandContext(ctx, "git", "ls-files", "-z", "--cached", "--others", "--exclude-standard", "--deduplicate",
		"--", ".", ":(exclude)"+workerDir, ":(exclude)"+reviewDirPrefix+"*")
	// Git can omit an unreadable directory with a warning and exit zero.
	var warnings bytes.Buffer
	ls.Dir, ls.Stderr = root, &warnings
	files, err := ls.Output()
	if err != nil || warnings.Len() != 0 {
		return unknown
	}
	src, err := os.OpenRoot(root)
	if err != nil {
		return unknown
	}
	defer src.Close()
	if os.Mkdir(filepath.Join(dir, "tree"), 0o700) != nil {
		return unknown
	}
	dst, err := os.OpenRoot(filepath.Join(dir, "tree"))
	if err != nil {
		return unknown
	}
	defer dst.Close()
	var refused []string
	locks := map[string]bool{}
	for _, path := range strings.Split(string(files), "\x00") {
		if path == "" || privateBuildPath(path) {
			continue
		}
		if ctx.Err() != nil || !fs.ValidPath(path) {
			return unknown
		}
		info, err := buildFile(src, path)
		if errors.Is(err, fs.ErrNotExist) {
			continue // tracked but deleted
		}
		if err != nil {
			return unknown
		}
		if credentialName(path) {
			refused = append(refused, path)
			continue
		}
		switch filepath.Base(path) {
		case "Cargo.lock":
			locks[path] = true
		case "Cargo.toml":
			// A lock ignored by Git cannot travel with the workspace.
			lock := filepath.Join(filepath.Dir(path), "Cargo.lock")
			if !locks[lock] && q.Args[0] != "go" {
				locks[lock] = false
			}
		}
		switch {
		case info.Mode()&fs.ModeSymlink != 0:
			target, err := src.Readlink(path)
			if err != nil || !utf8.ValidString(target) || dst.MkdirAll(filepath.Dir(path), 0o700) != nil || dst.Symlink(target, path) != nil {
				return unknown
			}
		case info.Mode().IsRegular():
			if info.Mode().Perm()&0o444 == 0 || copyFile(src, dst, path, info.Mode().Perm(), io.Discard) != nil ||
				dst.Chtimes(path, info.ModTime(), info.ModTime()) != nil {
				return unknown
			}
		default:
			return unknown
		}
	}
	// A folder with nothing to copy is not there on the host. Check before
	// running anything in the snapshot's copy of it.
	if q.Dir != "" && !buildFolder(dst, q.Dir) {
		return "folder"
	}
	if len(refused) == 0 {
		if why := stageCargo(ctx, src, dst, locks, q); why != "" {
			// The suggested command's paths are the root's.
			if q.Dir != "" && strings.HasPrefix(why, "cargo: ") {
				why += " from the worktree root"
			}
			return why
		}
	}
	return scanBuildTree(ctx, dir, cache, dst, q, refused)
}

// Check the final snapshot, including Cargo's generated files.
func scanBuildTree(ctx context.Context, dir, cache string, dst *os.Root, q BuildRequest, refused []string) string {
	const unknown = "secret: a file name"
	var last map[string]string
	if data, err := os.ReadFile(cache); err == nil {
		if json.Unmarshal(data, &last) != nil {
			last = nil
		}
	}
	var names strings.Builder
	names.WriteString(q.Job + "\n" + q.Dir + "\n")
	for _, p := range q.Out {
		names.WriteString(p + "\n")
	}
	hashes := map[string]string{}
	for _, path := range refused {
		names.WriteString(path + "\n")
	}
	err := fs.WalkDir(dst.FS(), ".", func(path string, entry fs.DirEntry, err error) error {
		if err != nil || ctx.Err() != nil || !fs.ValidPath(path) || privateBuildPath(path) {
			return fs.ErrInvalid
		}
		if entry.IsDir() {
			return nil
		}
		names.WriteString(path + "\n")
		if credentialName(path) {
			refused = append(refused, path)
			return nil
		}
		if entry.Type()&fs.ModeSymlink != 0 {
			target, err := dst.Readlink(path)
			if err != nil || !utf8.ValidString(target) {
				return fs.ErrInvalid
			}
			names.WriteString(target + "\n")
			return nil
		}
		if !entry.Type().IsRegular() {
			return fs.ErrInvalid
		}
		file, err := dst.Open(path)
		if err != nil {
			return err
		}
		defer file.Close()
		h := sha256.New()
		if _, err := io.Copy(h, file); err != nil {
			return err
		}
		hashes[path] = hex.EncodeToString(h.Sum(nil))
		if last[path] != hashes[path] {
			link := filepath.Join(dir, "scan", "files", path)
			if err := os.MkdirAll(filepath.Dir(link), 0o700); err != nil {
				return err
			}
			return os.Link(filepath.Join(dst.Name(), path), link)
		}
		return nil
	})
	if err != nil {
		return unknown
	}
	// Names and arguments are always scanned, including a name we refused
	// by extension: it might itself contain a secret we must not print.
	if err := os.MkdirAll(filepath.Join(dir, "scan"), 0o700); err != nil {
		return unknown
	}
	if os.WriteFile(filepath.Join(dir, "scan", "names"), []byte(names.String()), 0o600) != nil ||
		os.WriteFile(filepath.Join(dir, "scan", "args"), []byte(strings.Join(q.Args, "\n")), 0o600) != nil ||
		os.WriteFile(filepath.Join(dir, "default.toml"), []byte("[extend]\nuseDefault = true\n"), 0o600) != nil ||
		writeJSON(filepath.Join(dir, "hashes"), hashes) != nil {
		return unknown
	}
	if hit := scanBuild(ctx, dir); hit != "" {
		return "secret: " + hit
	}
	if len(refused) != 0 {
		return "secret: " + refused[0]
	}
	return ""
}

// Run outside the repository. Neither the working directory nor the scan
// root contains the project's ignore file. Never echo scanner diagnostics.
func scanBuild(ctx context.Context, dir string) string {
	cmd := exec.CommandContext(ctx, "gitleaks", "dir", "--config", "default.toml", "--ignore-gitleaks-allow",
		"--no-banner", "--log-level", "warn", "--redact", "--report-format", "json", "--report-path", "-", "scan")
	cmd.Dir = dir
	var warnings bytes.Buffer
	cmd.Stderr = &warnings
	report, err := cmd.Output()
	var hits []struct{ File string }
	if json.Unmarshal(report, &hits) != nil || hits == nil {
		return "a file name"
	}
	if err == nil && warnings.Len() == 0 && len(hits) == 0 {
		return ""
	}
	var path string
	for _, hit := range hits {
		switch hit.File {
		case "scan/names":
			return "a file name"
		case "scan/args":
			return "an argument"
		default:
			if p, ok := strings.CutPrefix(hit.File, "scan/files/"); ok && fs.ValidPath(p) {
				path = p
			}
		}
	}
	if path != "" {
		return path
	}
	return "a file name"
}
