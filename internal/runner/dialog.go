package runner

import (
	"context"
	"errors"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/white07S/coordinator-core/internal/dispatch"
)

// A Claude Code dialog: folder trust, a one-time announcement with a menu, any question
// that waits for a key. Its sign is Claude Code's key hint footer at the bottom of the screen:
// segments "<key> to <action>" joined by " · " ("↑↓ to navigate · Enter to confirm · Esc to skip
// for now"; Claude Code builds them from a key and a description, so the actions vary). A working
// or idle session has its input box and status lines there instead ("esc to interrupt" is
// lowercase), so the same words in a tool's output higher up, or in prose ("Press Enter to …"),
// do not count.
var hintSegment = regexp.MustCompile(`^(Enter|Esc|Tab|Space|[↑↓←→]+|↑/↓|←/→) to [a-z]`)

// footerLine says whether a line holds a key hint segment. The usage-limit countdown
// ("Continuing shortly · Esc to cancel") is no question: it goes on by itself.
func footerLine(l string) bool {
	if strings.HasPrefix(l, "Continuing ") {
		return false
	}
	for _, seg := range strings.Split(l, "·") {
		if hintSegment.MatchString(strings.TrimSpace(seg)) {
			return true
		}
	}
	return false
}

// titleReach is how far above its footer a dialog's title is looked for: further up is the
// session's own output, never sent as a title.
const titleReach = 12

// ruleLine is the horizontal rule Claude Code draws above a dialog.
var ruleLine = regexp.MustCompile(`^─{10,}$`)

// busyHint marks the footer of a session that is running a command or tool: its background and
// interrupt hints, whatever the key and case.
var busyHint = regexp.MustCompile(`(?i)to (run in background|interrupt)`)

// working says whether the footer line belongs to a running command or to the input box's status
// area, not to a dialog: the line holds a busy hint, or the nearest rule above it closes the input
// box (a rule, a prompt line, then that rule), so the footer is the status line below the box.
func working(lines []string, footer int) bool {
	if busyHint.MatchString(lines[footer]) {
		return true
	}
	for i := footer - 1; i >= 0 && i >= footer-titleReach; i-- {
		if ruleLine.MatchString(lines[i]) {
			return i >= 2 && strings.HasPrefix(lines[i-1], "❯") && ruleLine.MatchString(lines[i-2])
		}
	}
	return false
}

// Dialog says whether a captured pane shows a dialog, and its title (its first line, clipped);
// "" when none. The runner never answers one: that stays the owner's.
func Dialog(pane string) string {
	var lines []string
	for _, l := range strings.Split(pane, "\n") {
		if l = strings.TrimSpace(l); l != "" {
			lines = append(lines, l)
		}
	}
	footer := -1
	for i := len(lines) - 1; i >= 0 && i >= len(lines)-3; i-- {
		if footerLine(lines[i]) {
			footer = i
			break
		}
	}
	if footer < 0 || working(lines, footer) {
		return ""
	}
	// The title: the first line after the rule just above the footer (within titleReach); with no
	// rule there, the footer itself names it.
	title := lines[footer]
	for i := footer - 1; i >= 0 && i >= footer-titleReach; i-- {
		if ruleLine.MatchString(lines[i]) {
			if i+1 < footer {
				title = lines[i+1]
			}
			break
		}
	}
	if r := []rune(title); len(r) > 120 {
		title = string(r[:120]) + "…"
	}
	return title
}

// dialog captures the session's pane and gives the dialog it shows ("" when none); ok false when
// the pane could not be read.
func (c *Claude) dialog(ctx context.Context, name string) (title string, ok bool) {
	out, err := c.tmux(ctx, "capture-pane", "-p", "-t", "="+name+":")
	if err != nil {
		return "", false
	}
	return Dialog(string(out)), true
}

// watchStart watches a new pane for StartWatch: a dialog there fails the start, and the session is
// ended (nobody answers it, and typing into it could pick an option). It stops watching once the
// session's transcript is written (its first turn has begun), or at the deadline (a slow start;
// the dispatcher's worker-silent notice covers what comes later). A session it could not end is
// not failed (the coordinator would take it for gone and give its worktree away): the start
// stands, and Status reports the dialog, as for a running session held at one.
func (c *Claude) watchStart(ctx context.Context, name, transcript string, secrets []string) error {
	if c.StartWatch <= 0 {
		return nil
	}
	every := min(time.Second, c.StartWatch/10)
	deadline := time.Now().Add(c.StartWatch)
	for {
		if title, _ := c.dialog(ctx, name); title != "" {
			if _, err := c.tmux(ctx, "kill-session", "-t", "="+name); err != nil && !tmuxGone(err) {
				c.log().Warn("runner: a new session is at a dialog and could not be ended; watched as running",
					"tmux", name, "dialog", title, "err", redact(err, secrets...))
				return nil
			}
			// The error is the dialog's title after the prefix: the coordinator keeps it for the notice.
			return redact(errors.New(dispatch.DialogPrefix+title), secrets...)
		}
		if _, err := os.Stat(transcript); err == nil || time.Now().After(deadline) {
			return nil
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(every):
		}
	}
}
