// Package scripts holds the repository's scripts that the program also runs itself.
package scripts

import _ "embed"

// Leakscan is leakscan.py: the commit hook's and CI's scanner, which the runner also runs on the
// commits a worker pushes.
//
//go:embed leakscan.py
var Leakscan string
