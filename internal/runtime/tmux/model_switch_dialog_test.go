package tmux

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func readModelSwitchCapture(t *testing.T, name string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("testdata", "codex-model-switch", name))
	if err != nil {
		t.Fatalf("reading capture: %v", err)
	}
	return string(data)
}

// The dialog is read off real captures of Codex CLI 0.170.0, at widths that
// wrap its descriptions (80) and its labels (40), and in its older wording.
func TestParseModelSwitchDialogReadsTheLiveDialog(t *testing.T) {
	const older = "  Approaching rate limits\n" +
		"  Switch to gpt-5.4-mini for lower credit usage?\n\n" +
		"  1. Switch to gpt-5.4-mini\n" +
		"› 2. Keep current model\n" +
		"  3. Keep current model (never show again)\n\n" +
		"  Press enter to confirm or esc to go back\n\n\n"
	narrow := readModelSwitchCapture(t, "0.170.0-40x30.txt")
	for name, tc := range map[string]struct {
		pane              string
		highlighted, rows int
	}{
		"100 columns":        {readModelSwitchCapture(t, "0.170.0-100x30.txt"), 0, 3},
		"80 columns":         {readModelSwitchCapture(t, "0.170.0-80x24.txt"), 0, 3},
		"40 columns":         {narrow, 0, 3},
		"older wording":      {older, 1, 3},
		"no key hint":        {strings.Split(older, "  Press enter")[0], 1, 3},
		"no highlight drawn": {strings.ReplaceAll(older, "›", " "), -1, 3},
		"two highlights":     {strings.Replace(older, "  1.", "› 1.", 1), -1, 3},
	} {
		t.Run(name, func(t *testing.T) {
			d := parseModelSwitchDialog(tc.pane)
			if d == nil {
				t.Fatalf("no dialog read from:\n%s", tc.pane)
			}
			if d.keep != 1 || d.highlighted != tc.highlighted || d.rows != tc.rows {
				t.Fatalf("keep=%d highlighted=%d rows=%d, want 1, %d, %d", d.keep, d.highlighted, d.rows, tc.highlighted, tc.rows)
			}
		})
	}
}

// Anything but the live dialog reads as none, so no key is sent for it.
func TestParseModelSwitchDialogIgnoresOtherText(t *testing.T) {
	dialog := readModelSwitchCapture(t, "0.170.0-80x24.txt")
	const composer = "\n\n› Ask Codex to do anything\n\n  gpt-6 default · /tmp/demo\n"
	for name, pane := range map[string]string{
		"empty":                            "",
		"the composer after the answer":    readModelSwitchCapture(t, "0.170.0-80x24-after-keep.txt"),
		"quoted above a composer":          dialog + composer,
		"quoted in the composer":           "› " + strings.TrimSpace(dialog) + "\n\n  gpt-6 default · /tmp/demo\n",
		"prose about rate limits":          "• We are approaching rate limits. I'll switch to backoff and keep the current model.",
		"prose with both labels":           "• Choose \"Switch to gpt-6-luna\" or \"Keep current model\".",
		"a menu with other text in it":     "› 1. Switch to gpt-6-luna\n  2. Keep current model\nand so on",
		"only the row that hides the menu": "› 1. Switch to gpt-6-luna\n  2. Keep current model (never show again)",
		"a permission prompt":              "Do you want to proceed?\n❯ 1. Yes\n  2. No\n\nEsc to cancel",
	} {
		t.Run(name, func(t *testing.T) {
			if d := parseModelSwitchDialog(pane); d != nil {
				t.Fatalf("read %+v from:\n%s", d, pane)
			}
		})
	}
}
