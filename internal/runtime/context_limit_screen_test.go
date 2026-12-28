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
	} {
		t.Run(name, func(t *testing.T) {
			if got := ContainsContextLimitScreen(tc.pane); got != tc.want {
				t.Fatalf("ContainsContextLimitScreen = %v, want %v for\n%s", got, tc.want, tc.pane)
			}
		})
	}
}
