package runner

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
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
func stageBuild(ctx context.Context, dir, cache string, q BuildRequest) string {
	const unknown = "a file name"
	var last map[string]string
	if data, err := os.ReadFile(cache); err == nil {
		if json.Unmarshal(data, &last) != nil {
			last = nil
		}
	}
	ls := exec.CommandContext(ctx, "git", "ls-files", "-z", "--cached", "--others", "--exclude-standard", "--deduplicate",
		"--", ".", ":(exclude)"+workerDir, ":(exclude)"+reviewDirPrefix+"*")
	// Git can omit an unreadable directory with a warning and exit zero.
	var warnings bytes.Buffer
	ls.Stderr = &warnings
	files, err := ls.Output()
	if err != nil || warnings.Len() != 0 {
		return unknown
	}
	src, err := os.OpenRoot(".")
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
	var names strings.Builder
	names.WriteString(q.Job + "\n")
	for _, p := range q.Out {
		names.WriteString(p + "\n")
	}
	hashes := map[string]string{}
	var refused string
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
		names.WriteString(path + "\n")
		if credentialName(path) {
			refused = path
			continue
		}
		switch {
		case info.Mode()&fs.ModeSymlink != 0:
			target, err := src.Readlink(path)
			if err != nil || !utf8.ValidString(target) || dst.MkdirAll(filepath.Dir(path), 0o700) != nil || dst.Symlink(target, path) != nil {
				return unknown
			}
			names.WriteString(target + "\n")
		case info.Mode().IsRegular():
			h := sha256.New()
			if info.Mode().Perm()&0o444 == 0 || copyFile(src, dst, path, info.Mode().Perm(), h) != nil ||
				dst.Chtimes(path, info.ModTime(), info.ModTime()) != nil {
				return unknown
			}
			hashes[path] = hex.EncodeToString(h.Sum(nil))
			if last[path] != hashes[path] {
				link := filepath.Join(dir, "scan", "files", path)
				if os.MkdirAll(filepath.Dir(link), 0o700) != nil || os.Link(filepath.Join(dst.Name(), path), link) != nil {
					return unknown
				}
			}
		default:
			return unknown
		}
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
		return hit
	}
	return refused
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
