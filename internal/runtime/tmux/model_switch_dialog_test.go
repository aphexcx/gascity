package tmux

import (
	"maps"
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

// olderModelSwitchDialog is the dialog in its older wording.
const olderModelSwitchDialog = "  Approaching rate limits\n" +
	"  Switch to gpt-5.4-mini for lower credit usage?\n\n" +
	"  1. Switch to gpt-5.4-mini\n" +
	"› 2. Keep current model\n" +
	"  3. Keep current model (never show again)\n\n" +
	"  Press enter to confirm or esc to go back\n\n\n"

// The dialog is read off real captures of Codex CLI 0.170.0, at widths that
// wrap its descriptions (80) and its labels (40), and in its older wording.
func TestParseModelSwitchDialogReadsTheLiveDialog(t *testing.T) {
	for name, tc := range map[string]struct {
		pane              string
		highlighted, rows int
	}{
		"100 columns":   {readModelSwitchCapture(t, "0.170.0-100x30.txt"), 0, 3},
		"80 columns":    {readModelSwitchCapture(t, "0.170.0-80x24.txt"), 0, 3},
		"40 columns":    {readModelSwitchCapture(t, "0.170.0-40x30.txt"), 0, 3},
		"older wording": {olderModelSwitchDialog, 1, 3},
		"two rows":      {strings.Replace(olderModelSwitchDialog, "  3. Keep current model (never show again)\n", "", 1), 1, 2},
		"a model's name wrapped in its row": {
			strings.Replace(olderModelSwitchDialog, "1. Switch to gpt-5.4-mini", "1. Switch to gpt-5.4-\n     mini", 1), 1, 3,
		},
	} {
		t.Run(name, func(t *testing.T) {
			d := parseModelSwitchDialog(tc.pane)
			if d == nil || !d.whole || d.highlighted != tc.highlighted || d.rows != tc.rows {
				t.Fatalf("read %+v, want it whole, highlighted=%d rows=%d, from:\n%s", d, tc.highlighted, tc.rows, tc.pane)
			}
		})
	}
}

// draftOf shows text in Codex's composer, which indents it under its prompt.
func draftOf(text string) string {
	return "› " + strings.ReplaceAll(strings.TrimRight(text, "\n"), "\n", "\n  ") + "\n\n  gpt-6 default · /tmp/demo\n"
}

// A screen that may be the dialog but differs from it anywhere is neither whole,
// so it gets no key, nor passed for a pane without the dialog.
func TestParseModelSwitchDialogKnowsWhatItCannotTell(t *testing.T) {
	change := func(old, changed string) string {
		t.Helper()
		if !strings.Contains(olderModelSwitchDialog, old) {
			t.Fatalf("no %q in the dialog", old)
		}
		return strings.ReplaceAll(olderModelSwitchDialog, old, changed)
	}
	for name, pane := range map[string]string{
		"no key hint":              change("  Press enter to confirm or esc to go back", ""),
		"no highlight drawn":       change("›", " "),
		"two highlights":           change("  1.", "› 1."),
		"another cursor":           change("›", ">"),
		"title above the pane":     strings.SplitN(olderModelSwitchDialog, "\n", 3)[2],
		"another row for Keep":     change("Keep current model\n", "Keep current model settings\n"),
		"a switch to another one":  change("1. Switch to gpt-5.4-mini", "1. Switch to gpt-6"),
		"another question":         change("for lower credit usage?", "and pay less?"),
		"a row nobody has seen":    change("\n\n  Press", "\n  4. Ask me later\n\n  Press"),
		"rows in another order":    change("  3. Keep", "  4. Keep"),
		"another key hint":         change("Press enter to confirm or esc to go back", "↵ select"),
		"something below the hint": change("\n\n\n", "\n\n  gpt-6 default · /tmp/demo\n"),
		"another key hint right below a message once sent": "› first message\n\n" + change("Press enter to confirm or esc to go back", "↵ select"),
		"a key hint without a key gc knows":                change("Press enter to confirm or esc to go back", "return select · q back"),
	} {
		t.Run(name, func(t *testing.T) {
			if d := parseModelSwitchDialog(pane); d == nil || d.whole {
				t.Fatalf("read %+v, want a dialog that is not whole, from:\n%s", d, pane)
			}
		})
	}
}

// The dialog is drawn from its title down. Cut off after any character, a
// capture of it reads neither as a pane without the dialog nor as whole.
func TestParseModelSwitchDialogReadsNoPartAsNone(t *testing.T) {
	panes := map[string]string{
		"older wording, on Keep":          olderModelSwitchDialog,
		"right below a message once sent": "› first message\n\n\n" + olderModelSwitchDialog,
	}
	for _, name := range []string{"0.170.0-100x30.txt", "0.170.0-80x24.txt", "0.170.0-40x30.txt"} {
		panes[name] = readModelSwitchCapture(t, name)
	}
	for name, pane := range panes {
		t.Run(name, func(t *testing.T) {
			title := strings.Index(pane, "  Approaching rate limits")
			for i := range strings.TrimRight(pane, "\n") {
				if i < title+len("  Approaching") {
					continue
				}
				if d := parseModelSwitchDialog(pane[:i]); d == nil || d.whole {
					t.Fatalf("read %+v, want a dialog that is not whole, from:\n%s", d, pane[title:i])
				}
			}
		})
	}
}

// Codex draws the dialog over its old composer, from the title down. These are
// screens of the real CLI in the middle of that: not yet the dialog, and not to
// be passed at first sight for a pane without it.
func TestParseModelSwitchDialogSeesItComingUpOverTheComposer(t *testing.T) {
	for _, name := range []string{"0.170.0-80x24-coming-up.txt", "0.170.0-40x30-coming-up.txt"} {
		t.Run(name, func(t *testing.T) {
			if d := parseModelSwitchDialog(readModelSwitchCapture(t, name)); d == nil || d.whole || d.maybeQuote == "" {
				t.Fatalf("read %+v, want the dialog coming up over the composer", d)
			}
		})
	}
}

// A draft that quotes the first rows of the dialog looks at first sight like
// the dialog coming up under a message once sent.
func TestParseModelSwitchDialogSeesWhatMayBeAQuoteInADraft(t *testing.T) {
	for _, quote := range []string{"", "Switch to gpt-6-luna for lower credit usage?", "and nothing else"} {
		pane := draftOf("Codex said:\nApproaching rate limits\n" + quote)
		if d := parseModelSwitchDialog(pane); d == nil || d.whole || d.maybeQuote == "" {
			t.Errorf("read %+v, want what may be a quote, from:\n%s", d, pane)
		}
	}
}

// The old composer's last row can be all that is left of it. The dialog may
// come up right below a message once sent.
func TestParseModelSwitchDialogSeesItComingUpOverTheStatusRow(t *testing.T) {
	menu, _, _ := strings.Cut(olderModelSwitchDialog, "\n\n  Press")
	for _, above := range []string{"• Reply 1.\n\n", "› first message\n\n"} {
		pane := above + menu + "\n\n  ← for agents · ? for shortcuts\n"
		if d := parseModelSwitchDialog(pane); d == nil || d.whole {
			t.Errorf("read %+v, want a dialog that is not whole, from:\n%s", d, pane)
		}
	}
}

// Anything but the live dialog reads as none, so no key is sent for it.
func TestParseModelSwitchDialogIgnoresOtherText(t *testing.T) {
	dialog := readModelSwitchCapture(t, "0.170.0-80x24.txt")
	const composer = "\n\n› Ask Codex to do anything\n\n  gpt-6 default · /tmp/demo\n"
	texts := map[string]string{
		"empty":                            "",
		"the composer after the answer":    readModelSwitchCapture(t, "0.170.0-80x24-after-keep.txt"),
		"quoted above a composer":          dialog + composer,
		"quoted in the composer":           draftOf(strings.TrimSpace(olderModelSwitchDialog)),
		"quoted further down the composer": draftOf("Codex said:\n" + olderModelSwitchDialog),
		"prose about rate limits":          "• We are approaching rate limits. I'll switch to backoff and keep the current model.",
		"prose with both labels":           "• Choose \"Switch to gpt-6-luna\" or \"Keep current model\".",
		"a menu with other text in it":     "› 1. Switch to gpt-6-luna\n  2. Keep current model\nand so on",
		"only the row that hides the menu": "› 1. Switch to gpt-6-luna\n  2. Keep current model (never show again)",
		"a permission prompt":              "Do you want to proceed?\n❯ 1. Yes\n  2. No\n\nEsc to cancel",
		"quoted above a list being typed":  dialog + "\n\n› 1. Switch to gpt-6-luna\n  2. Keep current model\n\n  gpt-6 default · /tmp/demo\n",
		"quoted above another composer":    dialog + "\n\n❯ \n",
		"its title in prose":               "• Approaching rate limits\n  is what Codex writes.",
	}
	maps.Copy(texts, ordinaryModelSwitchTexts)
	for name, pane := range texts {
		t.Run(name, func(t *testing.T) {
			if d := parseModelSwitchDialog(pane); d != nil {
				t.Fatalf("read %+v from:\n%s", d, pane)
			}
		})
	}
}
