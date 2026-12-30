package runtime

import (
	"strings"
	"testing"
)

const contextLimitRow = "  ⎿ \u00a0Context limit reached · /compact or /clear to continue"

// claudePane draws a Claude Code pane: what the session printed, the prompt box
// with typed in it, and the foot under the box.
func claudePane(printed, typed, foot string) string {
	rule := strings.Repeat("─", 78)
	return printed + "\n\n" + rule + "\n❯\u00a0" + typed + "\n" + rule + "\n" + foot + "\n\n"
}

func TestContainsContextLimitScreen(t *testing.T) {
	const idleFoot = "  ⏵⏵ bypass permissions on (shift+tab to cycle)"
	for name, tc := range map[string]struct {
		pane string
		want bool
	}{
		"the refusal is the last thing printed":   {claudePane("❯ go on\n"+contextLimitRow, "", idleFoot), true},
		"in color":                                {claudePane("❯ go on\n\x1b[31m"+contextLimitRow+"\x1b[0m", "", idleFoot), true},
		"with the shorter advice":                 {claudePane("❯ go on\n  ⎿ \u00a0Context limit reached · /compact to continue", "", idleFoot), true},
		"about something else":                    {claudePane("❯ go on\n  ⎿ \u00a0Context limit raised to 1M", "", idleFoot), false},
		"with the hint above the box":             {claudePane(contextLimitRow+"\n                    new task? /clear to save 990k tokens", "", idleFoot), true},
		"with unsent text in the box":             {claudePane(contextLimitRow, "are you there?", idleFoot), true},
		"a turn runs under it":                    {claudePane(contextLimitRow, "", idleFoot+" · esc to interrupt"), false},
		"a later turn answered":                   {claudePane(contextLimitRow+"\n\n❯ /compact\n\n⏺ Compacted. Going on with the tests.", "", idleFoot), false},
		"the session only quotes the line":        {claudePane("⏺ The pane said: Context limit reached · /compact or /clear to continue", "", idleFoot), false},
		"the line is only in the box":             {claudePane("⏺ Done.", "Context limit reached · /compact or /clear to continue", idleFoot), false},
		"an ordinary idle pane":                   {claudePane("⏺ Done.", "", idleFoot), false},
		"no prompt box, as after a crash to a sh": {"⏺ Done.\n$ ", false},
		"empty": {"", false},

		// As Claude Code 2.1.358 draws them.
		"after the result of a tool of the same turn": {claudePane("⏺ Bash(echo one)\n  ⎿  one\n"+contextLimitRow, "", idleFoot), true},
		"after tools that are summed up in a row":     {claudePane("❯ go on\n\n  Ran 1 shell command\n"+contextLimitRow, "", idleFoot), true},
		"with a status line above the foot":           {claudePane(contextLimitRow, "", "  13:09:48\n"+idleFoot), true},
		"with a background agent under the foot":      {claudePane(contextLimitRow, "", idleFoot+" · ↓ to manage\n  ⏺ main\n  ◯ general-purpose  Long audit"), true},
		"a tool's whole output is the line":           {claudePane("⏺ Bash(cat line.txt)\n"+contextLimitRow, "", idleFoot), false},
		"the same, with a long command":               {claudePane("⏺ Bash(cat a/very/long/name/of/a/file\n      line.txt)\n"+contextLimitRow, "", idleFoot), false},
		"a person's command printed the line":         {claudePane("!  cat line.txt\n"+contextLimitRow, "", idleFoot), false},
		"an old box, with other output under it":      {claudePane(contextLimitRow, "", idleFoot+"\n$ make test\nok"), false},
		"an old box, with a prompt right under it":    {claudePane(contextLimitRow, "", "$ "), false},
		"two rules with something else between them":  {strings.Replace(claudePane(contextLimitRow, "", idleFoot), "❯", "|", 1), false},
		"two rules with nothing between them":         {contextLimitRow + "\n\n" + strings.Repeat(strings.Repeat("─", 78)+"\n", 2) + idleFoot, false},
	} {
		t.Run(name, func(t *testing.T) {
			if got := ContainsContextLimitScreen(tc.pane); got != tc.want {
				t.Fatalf("ContainsContextLimitScreen = %v, want %v for\n%s", got, tc.want, tc.pane)
			}
		})
	}
}

// narrowPane is a pane forty columns wide, as one attached through a small window
// is: whatever is longer stands on several rows.
func narrowPane(printed, foot string) string {
	rule := strings.Repeat("─", 40)
	return printed + "\n" + rule + "\n❯\u00a0\n" + rule + "\n" + foot + "\n"
}

func TestContainsContextLimitScreenAcrossWrappedRows(t *testing.T) {
	const (
		foot    = "  ⏵⏵ bypass permissions on"
		refusal = "  ⎿  Context limit reached · /compact or\n     /clear to continue"
		hint    = "\n            new task? /clear to save\n                         990k tokens"
		// As Claude Code 2.1.358 draws it with auto-compact turned off, 60 columns wide.
		noCompact = "❯ go on\n  ⎿  Context limit reached · /compact or /clear to continue\n     · auto-compact is off · /config to turn it on\n\n"
	)
	for name, tc := range map[string]struct {
		pane string
		want bool
	}{
		"the advice wraps":                      {narrowPane("❯ continue\n"+refusal, foot), true},
		"the advice wraps, in color":            {narrowPane("❯ continue\n\x1b[31m  ⎿  Context limit reached · /compact or\x1b[0m\n\x1b[31m     /clear to continue\x1b[0m", foot), true},
		"the refusal itself wraps":              {narrowPane("❯ continue\n  ⎿  Context limit\n     reached · /compact\n     to continue", foot), true},
		"the terminal cuts inside a word":       {narrowPane("❯ continue\n  ⎿  Context limit reached · /compact or /c\nlear to continue", foot), true},
		"auto-compact is off":                   {narrowPane(strings.Replace(noCompact, "\n     ·", " ·", 1), foot), true},
		"auto-compact is off, wrapped":          {narrowPane(noCompact, foot), true},
		"auto-compact is off, with the hint":    {narrowPane(noCompact+hint, foot), true},
		"auto-compact is off, a later answer":   {narrowPane(noCompact+"⏺ Compacted. Going on.", foot), false},
		"the hint wraps":                        {narrowPane("❯ continue\n  ⎿  Context limit reached · /compact to continue"+hint, foot), true},
		"both wrap":                             {narrowPane("❯ continue\n"+refusal+hint, foot), true},
		"both wrap over a wrapped idle foot":    {narrowPane("❯ continue\n"+refusal+hint, foot+"\n  (shift+tab to cycle)"), true},
		"a turn runs under it":                  {narrowPane(refusal, foot+" · esc to interrupt"), false},
		"a turn runs, and its foot wraps":       {narrowPane(refusal, foot+" (shift+tab to cycle) · esc to\n  interrupt"), false},
		"a later turn answered":                 {narrowPane(refusal+"\n\n❯ /compact\n\n⏺ Compacted. Going on with\n  the tests.", foot), false},
		"a later turn answered above the hint":  {narrowPane(refusal+"\n\n⏺ Compacted."+hint, foot), false},
		"a later prompt waits for its answer":   {narrowPane(refusal+"\n\n❯ are you there?", foot), false},
		"a later command has a result":          {narrowPane(refusal+"\n\n❯ /compact\n  ⎿  Compacted", foot), false},
		"a tool printed the line and more":      {narrowPane("⏺ Bash(cat pane.txt)\n  ⎿  Context limit reached · /compact or\n     /clear to continue\n     $ exit", foot), false},
		"the session quotes it over two rows":   {narrowPane("⏺ The pane said: Context limit reached\n  · /compact or /clear to continue", foot), false},
		"another limit, over two rows":          {narrowPane("❯ go on\n  ⎿  Context limit raised to 1M, /compact\n     to continue", foot), false},
		"the hint alone, after an ended answer": {narrowPane("⏺ Done."+hint, foot), false},
	} {
		t.Run(name, func(t *testing.T) {
			if got := ContainsContextLimitScreen(tc.pane); got != tc.want {
				t.Fatalf("ContainsContextLimitScreen = %v, want %v for\n%s", got, tc.want, tc.pane)
			}
		})
	}
}
