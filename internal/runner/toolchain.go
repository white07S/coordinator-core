package runner

import (
	"fmt"
	"strings"
)

// toolchainCommands are, by a build command's first word, the commands whose output says which
// toolchain would run it. A first word that is not here is not built on a build host.
var toolchainCommands = map[string][][]string{
	"go":    {{"go", "version"}, {"go", "env", "GOOS", "GOARCH"}},
	"cargo": {{"cargo", "-V"}, {"rustc", "-vV"}},
	"just":  {{"go", "version"}, {"go", "env", "GOOS", "GOARCH"}, {"cargo", "-V"}, {"rustc", "-vV"}, {"just", "--version"}},
}

// Toolchain reports the versions of what a command starting with word needs, each under the
// command that gave it. run runs one such command in the tree and returns its standard output,
// so that go.mod and rust-toolchain.toml apply. A missing tool or a failing command is an error.
func Toolchain(word string, run func(args []string) (string, error)) (map[string]string, error) {
	commands, ok := toolchainCommands[word]
	if !ok {
		return nil, fmt.Errorf("unsupported command %q", word)
	}
	report := map[string]string{}
	for _, args := range commands {
		name := strings.Join(args, " ")
		out, err := run(args)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", name, err)
		}
		report[name] = strings.TrimSpace(out)
	}
	return report, nil
}
