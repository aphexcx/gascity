package runtime

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

// claudeTrustScreens are the trust screens of Claude Code 2.1.358 that gc
// answers, as a tmux pane shows them, by wording and pane width. Every screen
// comes up with "No, exit" chosen.
var claudeTrustScreens = []string{
	"folder-24", "folder-80", "folder-200",
	"repository-24", "repository-80", "repository-200",
}

// claudeHomeTrustScreens ask for trust in the user's home folder as well, a yes
// that only a person may give.
var claudeHomeTrustScreens = []string{"repository-and-home-30", "repository-and-home-80"}

func readClaudeTrustScreen(t *testing.T, name string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("testdata", "claude-trust-2.1.358", name+".txt"))
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func TestWorkspaceTrustConfirmKeysClaudeFolderAndRepositoryScreens(t *testing.T) {
	for _, name := range claudeTrustScreens {
		t.Run(name, func(t *testing.T) {
			screen := readClaudeTrustScreen(t, name)
			for _, tc := range []struct {
				state, content string
				want           []string
			}{
				{"no chosen", screen, []string{"Down", "Enter"}},
				{"no chosen under scrollback", trustDialogScrollback + screen, []string{"Down", "Enter"}},
				{"no chosen under an older session, after a relaunch", claudeReadyScreen + "\n" + screen, []string{"Down", "Enter"}},
				{"no chosen under an older trust screen", realTrustDialogNoExitSelected + "\n" + screen, []string{"Down", "Enter"}},
				{"yes chosen", chooseClaudeTrustRow(screen), []string{"Enter"}},
			} {
				if !containsWorkspaceTrustDialog(tc.content) {
					t.Errorf("%s: containsWorkspaceTrustDialog() = false, want true", tc.state)
				}
				keys, ok := workspaceTrustConfirmKeys(tc.content)
				if !ok || !reflect.DeepEqual(keys, tc.want) {
					t.Errorf("%s: workspaceTrustConfirmKeys() = %v, %v, want %v, true", tc.state, keys, ok, tc.want)
				}
			}
		})
	}
}

func TestWorkspaceTrustConfirmKeysClaudeScreenInAClosedBox(t *testing.T) {
	for name, screen := range map[string]string{"folder": readClaudeTrustScreen(t, "folder-80"), "older": realTrustDialogNoExitSelected} {
		boxed := "╭──────╮\n"
		for line := range strings.Lines(strings.TrimSpace(strings.TrimLeft(screen, "\n─"))) {
			boxed += "│ " + strings.TrimSuffix(line, "\n") + " │\n"
		}
		keys, ok := workspaceTrustConfirmKeys(boxed + "╰──────╯\n")
		if want := []string{"Down", "Enter"}; !ok || !reflect.DeepEqual(keys, want) {
			t.Errorf("%s: workspaceTrustConfirmKeys() = %v, %v, want %v, true", name, keys, ok, want)
		}
	}
}

func TestWorkspaceTrustConfirmKeysClaudeScreenWithYesFirst(t *testing.T) {
	const content = ` Trust this repository?

 Files here can run code without asking. Learn more

   Yes, I trust this repository
 ❯ No, exit

 enter to confirm · esc to cancel`

	keys, ok := workspaceTrustConfirmKeys(content)
	if want := []string{"Up", "Enter"}; !ok || !reflect.DeepEqual(keys, want) {
		t.Fatalf("workspaceTrustConfirmKeys() = %v, %v, want %v, true", keys, ok, want)
	}
}

func TestAcceptStartupDialogsAnswersClaudeFolderAndRepositoryScreens(t *testing.T) {
	for _, name := range claudeTrustScreens {
		t.Run(name, func(t *testing.T) {
			clock := useSteppedDialogClock(t)
			// Claude drops the first key after its first paint, so the answer
			// has to come from reading the screen again.
			pane := newFakeClaudeTrustPane(t, fakePaneOpts{clock: clock, dropDowns: 1, screen: readClaudeTrustScreen(t, name)})
			if err := AcceptStartupDialogsWithTimeout(context.Background(), 8*time.Second, pane.peek, pane.sendKeys); err != nil {
				t.Fatalf("AcceptStartupDialogsWithTimeout() error = %v", err)
			}
			if sent, confirmed := pane.result(); confirmed != "trust" {
				t.Fatalf("confirmed %q after %v, want the trust row", confirmed, sent)
			}
		})
	}
}

func TestClaudeHomeFolderTrustScreenIsLeftToAPerson(t *testing.T) {
	for _, name := range claudeHomeTrustScreens {
		screen := readClaudeTrustScreen(t, name)
		for state, content := range map[string]string{
			"no chosen":  screen,
			"yes chosen": chooseClaudeTrustRow(screen),
			"yes chosen under an older session, after a relaunch": claudeReadyScreen + "\n" + chooseClaudeTrustRow(screen),
			"yes chosen under an answered screen":                 readClaudeTrustScreen(t, "repository-80") + chooseClaudeTrustRow(screen),
			"yes chosen under words of the older screen":          "$ claude 'Do you trust this folder?'\n" + chooseClaudeTrustRow(screen),
			// Some words in the folder's path keep the title from being known.
			"yes chosen under words of the older screen, title unknown": "$ claude 'Do you trust this folder?'\n" +
				strings.Replace(chooseClaudeTrustRow(screen), " Files here", " /src/Claude Code v2\n\n Files here", 1),
			"yes chosen under words of the older screen, in a folder named after the plain question": "$ claude 'Do you trust this folder?'\n" +
				strings.Replace(chooseClaudeTrustRow(screen), " Files here", " /src/Trust this repository?\n\n Files here", 1),
		} {
			t.Run(name+"/"+state, func(t *testing.T) {
				if keys, ok := workspaceTrustConfirmKeys(content); ok {
					t.Errorf("workspaceTrustConfirmKeys() = %v, want no keys", keys)
				}
				useSteppedDialogClock(t)
				err := AcceptStartupDialogsWithTimeout(context.Background(), 8*time.Second,
					func(int) (string, error) { return content, nil },
					func(keys ...string) error {
						t.Errorf("the startup pass sent %v, want no keys", keys)
						return nil
					})
				if err != nil {
					t.Errorf("AcceptStartupDialogsWithTimeout() error = %v", err)
				}
				snapshots := make(chan string, 1)
				snapshots <- content
				close(snapshots)
				_, err = AcceptStartupDialogsFromStreamWithStatus(context.Background(), time.Second, snapshots,
					func(keys ...string) error {
						t.Errorf("the startup pass over the stream sent %v, want no keys", keys)
						return nil
					})
				if err != nil {
					t.Errorf("AcceptStartupDialogsFromStreamWithStatus() error = %v", err)
				}
			})
		}
	}
}

func TestWorkspaceTrustConfirmKeysClaudeScreenBelowAHomeFolderScreen(t *testing.T) {
	content := readClaudeTrustScreen(t, "repository-and-home-80") + readClaudeTrustScreen(t, "folder-80")
	if keys, ok := workspaceTrustConfirmKeys(content); !ok || !reflect.DeepEqual(keys, []string{"Down", "Enter"}) {
		t.Errorf("workspaceTrustConfirmKeys() = %v, %v, want Down and Enter", keys, ok)
	}
}

// The folder's path stands on the screen and may hold any words.
func TestClaudeTrustScreenInAFolderNamedAfterClaudeCode(t *testing.T) {
	screen := strings.Replace(readClaudeTrustScreen(t, "repository-80"), "/home/code/r\n", "/Claude Code videos\n", 1)
	if !strings.Contains(screen, "Claude Code videos") {
		t.Fatal("the path was not replaced")
	}
	if keys, ok := workspaceTrustConfirmKeys(screen); !ok || !reflect.DeepEqual(keys, []string{"Down", "Enter"}) {
		t.Errorf("workspaceTrustConfirmKeys() = %v, %v, want Down and Enter", keys, ok)
	}
	useSteppedDialogClock(t)
	err := VerifyWorkspaceTrustAnswered(context.Background(), claudeStartConfig(), func(int) (string, error) { return screen, nil })
	if !errors.Is(err, ErrWorkspaceTrustUnanswered) {
		t.Errorf("VerifyWorkspaceTrustAnswered() error = %v, want ErrWorkspaceTrustUnanswered", err)
	}
}

// A session at work may quote the screen. No key may reach it, least of all an
// Enter for the question it is asking just then.
func TestWorkspaceTrustConfirmKeysLeavesAQuotedScreenAlone(t *testing.T) {
	const quote = `❯ gc misses "Trust this repository?" with "Yes, I trust this repository" below.`
	const approval = `
────────────────────────────────────────────────────────────────────────────────
 Bash command

 Do you want to proceed?
 ❯ 1. Yes
   2. No`
	printed := "❯ Print the file.\n\n⏺ Bash(cat screen.txt)\n" + readClaudeTrustScreen(t, "repository-80")
	older := "⏺ Bash(cat screen.txt)\n" + realTrustDialogNoExitSelected
	for name, content := range map[string]string{
		"printed by a tool with yes chosen, at a request": chooseClaudeTrustRow(printed) + approval,
		"printed by a tool, at a request":                 printed + approval,
		"alone with yes chosen, at a request":             chooseClaudeTrustRow(readClaudeTrustScreen(t, "folder-80")) + approval,
		"above a list with no rule and no question":       chooseClaudeTrustRow(readClaudeTrustScreen(t, "folder-80")) + "\n Pick one\n ❯ 1. This\n   2. That",
		// Without its own cursor the quoted menu would take the input box's.
		"quoted without its cursor, above an input box":  strings.Replace(readClaudeTrustScreen(t, "folder-80"), "❯ No, exit", "  No, exit", 1) + "\n────\n❯ \n────",
		"above a question whose list has another cursor": chooseClaudeTrustRow(readClaudeTrustScreen(t, "folder-80")) + "\n Do you want to proceed?\n › 1. Yes\n   2. No",
		"older screen with yes chosen, at a request":     chooseClaudeTrustRow(older) + approval,
		"in the prompt, at work":                         quote + "\n\n────\n❯ \n────",
		"in the prompt, at a request":                    quote + "\n" + approval,
		"printed by a tool, at work":                     printed + "\n────\n❯ \n────",
	} {
		if keys, ok := workspaceTrustConfirmKeys(content); ok {
			t.Errorf("%s: workspaceTrustConfirmKeys() = %v, want no keys", name, keys)
		}
		useSteppedDialogClock(t)
		err := AcceptStartupDialogsWithTimeout(context.Background(), time.Second,
			func(int) (string, error) { return content, nil },
			func(keys ...string) error {
				t.Errorf("%s: the startup pass sent %v, want no keys", name, keys)
				return nil
			})
		if err != nil {
			t.Errorf("%s: AcceptStartupDialogsWithTimeout() error = %v", name, err)
		}
	}
}

func TestContainsWorkspaceTrustDialogIgnoresAQuotedRepositoryScreen(t *testing.T) {
	for name, content := range map[string]string{
		"inside a line": `gc misses "Trust this repository?" with "Yes, I trust this repository" below.`,
		"above the input box of the session that printed it": readClaudeTrustScreen(t, "repository-80") + "\n❯ \n",
	} {
		if containsWorkspaceTrustDialog(content) {
			t.Errorf("%s: containsWorkspaceTrustDialog() = true, want false", name)
		}
	}
}

// codexFolderTrustScreen is Codex's trust screen, whose question has the same
// words as Claude Code's.
const codexFolderTrustScreen = `  Trust this folder?

  /home/u/src/project

  Codex can read, edit, and run files here.

› Trust and continue
  Exit

  Press enter to continue`

func TestClaudeTrustLayoutLeavesCodexFolderScreenAlone(t *testing.T) {
	if containsWorkspaceTrustDialog(codexFolderTrustScreen) {
		t.Error("containsWorkspaceTrustDialog() = true for Codex's folder screen, want it left as it was")
	}
	if keys, ok := workspaceTrustConfirmKeys(codexFolderTrustScreen); ok {
		t.Errorf("workspaceTrustConfirmKeys() = %v for Codex's folder screen, want no keys", keys)
	}
}

const unknownClaudeTrustScreen = `
────────────────────────────────────────────────────────────────────────────────
 Trusting: Trust every worktree listed in this folder, now or later?

 /home/u/src/project

 ❯ Not now
   Open all of them

 enter to confirm · esc to cancel`

const claudeReadyScreen = ` ▐▛███▛█   Claude Code v2.1.358
▝▜██████▀  Fable 5.2 · API Usage Billing
 ▝▝   ▝▝   ~/src/project

❯ Do you trust this folder? Yes, I trust this folder.

∷ Working…

────────────────────────────────────────────────────────────────────────────────
❯ 
────────────────────────────────────────────────────────────────────────────────
  ⏵⏵ bypass permissions on (shift+tab to cycle)`

func claudeStartConfig() Config {
	return Config{ProviderName: "claude", ProcessNames: []string{"node", "claude"}}
}

func TestVerifyWorkspaceTrustAnsweredNamesTheScreenThatStands(t *testing.T) {
	for _, tc := range []struct{ name, content, want string }{
		{"unknown words", unknownClaudeTrustScreen, "Trusting: Trust every worktree listed in this folder, now or later?"},
		{"unknown words, trust only in the options", ` Is this place safe?

 ❯ Leave
   Trust it`, "Is this place safe?"},
		{"unknown words, no question mark", ` Folder trust needed

 ❯ 1. Leave
   2. Go on`, "Folder trust needed"},
		{"unknown words, the question below the title", ` Accessing workspace:

 /home/u/src/project

 Is this a project you made or
 one you trust?

 ❯ Leave
   Go on`, "Accessing workspace:"},
		{"unknown words asked as a wish", ` Do you want to continue in this folder?

 Go on only if you trust its files.

 ❯ No, exit
   Yes, continue`, "Do you want to continue in this folder?"},
		{"unknown words, a numbered menu some rows below", ` Do you want to work in this folder

 Is it one you trust?

 ❯ 1. No, exit
   2. Yes`, "Do you want to work in this folder"},
		{"unknown words, asked like an approval", ` Do you want to trust the files in this folder?

 ❯ 1. No, exit
   2. Yes`, "Do you want to trust the files in this folder?"},
		{"unknown words under an answered screen", readClaudeTrustScreen(t, "folder-80") + unknownClaudeTrustScreen, "Trusting: Trust every worktree listed in this folder, now or later?"},
		{"unknown words in a box", "│ Do you trust it here?\n│\n│ ❯ Leave\n│   Go on", "Do you trust it here?"},
		{"unknown words in color", "\x1b[1m Do you trust it here?\x1b[0m\n\n \x1b[36m❯ Leave\x1b[39m\n   Go on", "Do you trust it here?"},
		{"known screen that takes no key", readClaudeTrustScreen(t, "repository-80"), "Trust this repository?"},
		{"known older screen that takes no key", realTrustDialogNoExitSelected, "Accessing workspace:"},
		{"home folder", readClaudeTrustScreen(t, "repository-and-home-80"), "Trust this repository and your home folder?"},
		{"home folder, title wrapped", readClaudeTrustScreen(t, "repository-and-home-30"), "Trust this repository and your home folder?"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clock := useSteppedDialogClock(t)
			began := clock.Now()
			err := VerifyWorkspaceTrustAnswered(context.Background(), claudeStartConfig(), func(int) (string, error) { return tc.content, nil })
			if !errors.Is(err, ErrWorkspaceTrustUnanswered) {
				t.Fatalf("VerifyWorkspaceTrustAnswered() error = %v, want ErrWorkspaceTrustUnanswered", err)
			}
			if !strings.Contains(err.Error(), `"`+tc.want+`"`) || strings.Contains(err.Error(), "\n") {
				t.Errorf("error = %q, want one line that names %q", err, tc.want)
			}
			// A screen that was just answered needs a moment to go away.
			if stood := clock.Now().Sub(began); stood < dialogPollTimeout || stood > dialogPollTimeout+2*dialogPollInterval {
				t.Errorf("gave up after %v, want about %v", stood, dialogPollTimeout)
			}
		})
	}
}

func TestVerifyWorkspaceTrustAnsweredAcceptsOtherScreensAtOnce(t *testing.T) {
	codex := claudeStartConfig()
	codex.ProviderName, codex.ProcessNames = "codex", []string{"codex"}
	off := claudeStartConfig()
	accept := false
	off.AcceptStartupDialogs = &accept
	for _, tc := range []struct {
		name, content string
		cfg           Config
		looks         int
	}{
		{"ready", claudeReadyScreen, claudeStartConfig(), 1},
		{"ready after an answered screen", unknownClaudeTrustScreen + "\n" + claudeReadyScreen, claudeStartConfig(), 1},
		{"nothing drawn yet", "\n\n", claudeStartConfig(), 1},
		{"draft in a boxed input box", "╭──────────╮\n│ ❯ Trust? │\n╰──────────╯", claudeStartConfig(), 1},
		{"bare prompt", "❯ ", claudeStartConfig(), 1},
		{"permissions warning", `
────────────────────────────────────────────────────────────────────────────────
  WARNING: Claude Code running in Bypass Permissions mode

  By proceeding, you accept all responsibility for actions taken while running
  in Bypass Permissions mode.

  ❯ No, exit
    Yes, I accept

  enter to confirm · esc to cancel`, claudeStartConfig(), 1},
		// Left to a human on purpose when an import is outside the repository.
		{"external imports", `
────────────────────────────────────────────────────────────────────────────────
  Allow external CLAUDE.md file imports?

  This project's CLAUDE.md or .claude/rules imports files outside the current
  working directory. Never allow this for third-party repositories.

  External imports:
    /home/u/trust/x.md

  Important: Only use Claude Code with files you trust. Accessing untrusted
  files may pose security risks https://code.claude.com/docs/en/security

  ❯ No, disable external imports
    Yes, allow external imports

  enter to confirm · esc to disable`, claudeStartConfig(), 1},
		{"permissions warning under an answered screen", readClaudeTrustScreen(t, "folder-80") + `
────────────────────────────────────────────────────────────────────────────────
  WARNING: Claude Code running in Bypass Permissions mode

  ❯ No, exit
    Yes, I accept`, claudeStartConfig(), 1},
		// The session is at work: its first turn asks, not Claude's startup.
		{"request in words of no list, below the prompt", `❯ Find out whom the program trusts.

⏺ Looking.

 Run outside the sandbox?

 ❯ 1. Yes
   2. No`, claudeStartConfig(), 1},
		{"request in words of no list, below the banner", ` ▐▛███▛█   Claude Code v2.1.358
▝▜██████▀  Fable 5.2 · API Usage Billing

⏺ I looked at whom the program trusts.

 Run outside the sandbox?

 ❯ 1. Yes
   2. No`, claudeStartConfig(), 1},
		{"plan approval", `
❯ Plan the trust check.

────────────────────────────────────────────────────────────────────────────────
 Ready to code?

 Here is the plan: read the trust list, then compare.

 Would you like to proceed?

 ❯ 1. Yes
   2. No, keep planning`, claudeStartConfig(), 1},
		{"tool approval", `
❯ Look for the word.

────────────────────────────────────────────────────────────────────────────────
 Bash command
╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌
 │ grep -rn trust .
╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌
 This command requires approval

 Do you want to proceed?
 ❯ 1. Yes
   2. No

 Esc to cancel · Tab to amend`, claudeStartConfig(), 1},
		// Claude's pane keeps no history, so a long prompt or a long request
		// pushes the banner and the prompt's first row out of sight.
		{"tool approval alone", `  whom the program trusts.

────────────────────────────────────────────────────────────────────────────────
 Bash command
 │ grep -rn trust .
 This command requires approval

 Do you want to proceed?
 ❯ 1. Yes
   2. No`, claudeStartConfig(), 1},
		{"edit approval alone", `────────────────────────────────────────────────────────────────────────────────
 Edit file
 trust.go

 Do you want to make this edit to trust.go?
 ❯ 1. Yes
   2. No`, claudeStartConfig(), 1},
		{"new file approval alone", `────────────────────────────────────────────────────────────────────────────────
 Create file
 trust.go

 Do you want to create trust.go?
 ❯ 1. Yes
   2. No`, claudeStartConfig(), 1},
		{"overwrite approval alone", `────────────────────────────────────────────────────────────────────────────────
 Overwrite file
 trust.go

 Do you want to overwrite trust.go?
 ❯ 1. Yes
   2. No`, claudeStartConfig(), 1},
		{"fetch approval alone", `────────────────────────────────────────────────────────────────────────────────
 Fetch
 https://example.com/trust

 Do you want to allow Claude to fetch this content?
 ❯ 1. Yes
   2. No`, claudeStartConfig(), 1},
		{"hard-wrapped approval alone", `────────────────────────────────
 Edit file

 Do you want to make this edit t
 o a-long-name-that-says-trust-a
 nd-goes-on-and-on-until-it-fill
 s-four-rows.go?
   1. Yes
 ❯ 2. No`, claudeStartConfig(), 1},
		{"older edit approval alone", ` trust.go

 Approve edits?
 ❯ 1. Yes
   2. No`, claudeStartConfig(), 1},
		{"plan approval alone", `────────────────────────────────────────────────────────────────────────────────
 Here is the plan: read the trust list, then compare.

 Would you like to proceed?

 ❯ 1. Yes
   2. No, keep planning`, claudeStartConfig(), 1},
		{"limit menu alone", `  whom the program trusts.

 What do you want to do?

 ❯ 1. Stop and wait for the limit to reset
   2. Use another plan`, claudeStartConfig(), 1},
		{"question of the agent", `
────────────────────────────────────────────────────────────────────────────────
 ☐ Source

 Which source do you trust?

 ❯ 1. The first
   2. The second
   3. Type something.
────────────────────────────────────────────────────────────────────────────────
   4. Chat about this

 Enter to select · ↑/↓ to navigate · Esc to cancel`, claudeStartConfig(), 1},
		{"Codex", unknownClaudeTrustScreen, codex, 0},
		{"startup dialogs switched off", unknownClaudeTrustScreen, off, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			useSteppedDialogClock(t)
			looks := 0
			err := VerifyWorkspaceTrustAnswered(context.Background(), tc.cfg, func(int) (string, error) { looks++; return tc.content, nil })
			if err != nil {
				t.Errorf("VerifyWorkspaceTrustAnswered() error = %v, want nil", err)
			}
			if looks != tc.looks {
				t.Errorf("looked %d times, want %d", looks, tc.looks)
			}
		})
	}
}

func TestVerifyWorkspaceTrustAnsweredWaitsForAnAnsweredScreenToGo(t *testing.T) {
	useSteppedDialogClock(t)
	looks := 0
	err := VerifyWorkspaceTrustAnswered(context.Background(), claudeStartConfig(), func(int) (string, error) {
		if looks++; looks < 5 {
			return chooseClaudeTrustRow(readClaudeTrustScreen(t, "folder-80")), nil
		}
		return claudeReadyScreen, nil
	})
	if err != nil || looks != 5 {
		t.Fatalf("error = %v after %d looks, want nil after 5", err, looks)
	}
}

func TestVerifyWorkspaceTrustAnsweredEndsWithItsContext(t *testing.T) {
	useSteppedDialogClock(t)
	stands := func(int) (string, error) { return unknownClaudeTrustScreen, nil }

	late, cancel := context.WithDeadline(context.Background(), time.Unix(0, 0))
	defer cancel()
	if err := VerifyWorkspaceTrustAnswered(late, claudeStartConfig(), stands); !errors.Is(err, ErrWorkspaceTrustUnanswered) {
		t.Errorf("past the deadline: error = %v, want ErrWorkspaceTrustUnanswered", err)
	}

	stopped, stop := context.WithCancel(context.Background())
	stop()
	if err := VerifyWorkspaceTrustAnswered(stopped, claudeStartConfig(), stands); !errors.Is(err, context.Canceled) || errors.Is(err, ErrWorkspaceTrustUnanswered) {
		t.Errorf("canceled: error = %v, want context.Canceled alone", err)
	}

	unreadable := errors.New("no pane")
	if err := VerifyWorkspaceTrustAnswered(context.Background(), claudeStartConfig(), func(int) (string, error) { return "", unreadable }); !errors.Is(err, unreadable) || errors.Is(err, ErrWorkspaceTrustUnanswered) {
		t.Errorf("unreadable pane: error = %v, want the read error alone", err)
	}
}
