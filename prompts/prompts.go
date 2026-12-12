// Package prompts holds the texts given to sessions. They are files of their own
// so that they change only through a reviewed pull request; they are built into the program.
package prompts

import _ "embed"

// Build tells sessions how to use a configured build host. The runner replaces
// {{build}} with the build command and its shell-quoted paths.
//
//go:embed build.txt
var Build string

// Reviewer is the independent reviewer's instructions (they change only by a reviewed pull request);
// the coordinator appends the SPEC, DIFF, RULES, SETTLED and OPEN sections and how to deliver.
//
//go:embed reviewer.txt
var Reviewer string

// Arbiter is the instructions of the one arbiter a disputed finding may get.
//
//go:embed arbiter.txt
var Arbiter string

// Verifier is the instructions of the session that checks a finding quoted again after the
// worker answered it fixed.
//
//go:embed verifier.txt
var Verifier string
