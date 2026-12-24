package tmux

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/runtime"
)

// ownerFakeServer answers the ownership reads of one server that holds the
// sessions own (this city's) and theirs (another city's).
func ownerFakeServer(global string) (*Tmux, *fakeExecutor) {
	fe := &fakeExecutor{}
	fe.fn = func(args []string) (string, error) {
		line := strings.Join(args, " ")
		switch {
		case strings.HasSuffix(line, "show-environment -g"):
			return "PATH=/bin\n" + cityPathEnv + "=" + global, nil
		case strings.Contains(line, "show-environment -t =own "+cityPathEnv):
			return cityPathEnv + "=/cities/own", nil
		case strings.Contains(line, "show-environment"):
			return "", errors.New("tmux show-environment: unknown variable")
		case strings.Contains(line, "list-sessions"):
			return "own:42:$1:/cities/own:end\ntheirs:42:$2:/cities/other:end", nil
		case strings.Contains(line, "list-panes"):
			return "own\t0\tsleep\t\t42\t$1\t/cities/own\tend\ntheirs\t0\tsleep\t\t42\t$2\t/cities/other\tend", nil
		case strings.Contains(line, "display-message"):
			if strings.Contains(line, "=theirs:") {
				return "theirs:42:$2:/cities/other:end", nil
			}
			return "own:42:$1:/cities/own:end", nil
		}
		return "", nil
	}
	tm := &Tmux{cfg: Config{SocketName: "x"}, exec: fe}
	tm.owner = newCityOwner(tm, "/cities/own")
	return tm, fe
}

func callsWith(fe *fakeExecutor, verb string) int {
	n := 0
	for _, call := range fe.calls {
		if slices.Contains(call, verb) {
			n++
		}
	}
	return n
}

// On a volume that ignores case, a city restarted under another spelling of its
// path still knows its sessions.
func TestCityOwnerKnowsItsFolderInAnotherCase(t *testing.T) {
	city := filepath.Join(t.TempDir(), "alpha")
	if err := os.Mkdir(city, 0o755); err != nil {
		t.Fatal(err)
	}
	other := filepath.Join(filepath.Dir(city), "ALPHA")
	_, err := os.Stat(other)
	ignoresCase := err == nil
	if got := newCityOwner(&Tmux{}, city).isOwn(other); got != ignoresCase {
		t.Errorf("isOwn(%q) for the city at %q = %v, want %v on this volume", other, city, got, ignoresCase)
	}
}

// Ownership costs one call per listing. The server's global environment, and
// a session that could have inherited its city from it, are read once.
func TestCityOwnerListingCost(t *testing.T) {
	for _, tc := range []struct {
		global    string
		envReads  int
		wantNames []string
	}{
		{global: "/cities/none", envReads: 1, wantNames: []string{"own"}},
		{global: "/cities/own", envReads: 2, wantNames: []string{"own"}},
	} {
		tm, fe := ownerFakeServer(tc.global)
		for range 3 {
			names, err := tm.listOwnSessionNames()
			if err != nil || !slices.Equal(names, tc.wantNames) {
				t.Fatalf("global %q: listOwnSessionNames = %v, %v, want %v", tc.global, names, err, tc.wantNames)
			}
		}
		if got := callsWith(fe, "list-sessions"); got != 3 {
			t.Errorf("global %q: %d list calls for 3 listings", tc.global, got)
		}
		if got := callsWith(fe, "show-environment"); got != tc.envReads {
			t.Errorf("global %q: %d environment reads, want %d once per server", tc.global, got, tc.envReads)
		}
	}
}

func TestCityOwnerStateSnapshotHoldsOwnSessionsOnly(t *testing.T) {
	tm, _ := ownerFakeServer("")
	state, err := (&tmuxFetcher{tm: tm}).FetchState(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !state.Sessions["own"].Running || len(state.Sessions) != 1 {
		t.Fatalf("snapshot = %v, want only the city's own session", state.Sessions)
	}
}

// An owner that cannot be read is not a foreign owner: the listing and the
// snapshot fail, so callers keep what they last knew instead of reading one of
// the city's own sessions as gone.
func TestCityOwnerUnreadableOwnerFailsTheListing(t *testing.T) {
	tm, fe := ownerFakeServer("/cities/own")
	answer := fe.fn
	broken := errors.New("tmux show-environment: server busy")
	fe.fn = func(args []string) (string, error) {
		if slices.Contains(args, "=own") {
			return "", broken
		}
		return answer(args)
	}
	if names, err := tm.listOwnSessionNames(); !errors.Is(err, broken) {
		t.Errorf("listOwnSessionNames = %v, %v, want the read failure", names, err)
	}
	if _, err := (&tmuxFetcher{tm: tm}).FetchState(context.Background()); !errors.Is(err, broken) {
		t.Errorf("FetchState error = %v, want the read failure", err)
	}
	if err := tm.owner.require("own"); !errors.Is(err, broken) || !errors.Is(err, runtime.ErrRuntimeUnavailable) || errors.Is(err, runtime.ErrSessionNotOwned) {
		t.Errorf("require = %v, want the read failure and no verdict", err)
	}
}

// tmux gives up on a format after a time limit and prints what it has, so on a
// loaded host a row can end anywhere. A row cut after the name is settled by
// asking the session; one cut before it fails the listing.
func TestCityOwnerSettlesRowsCutShort(t *testing.T) {
	for _, cut := range []string{"own:", "own:42:", "own:42:$1:", "own:42:$1:/cities/ow"} {
		tm, fe := ownerFakeServer("/cities/none")
		answer := fe.fn
		fe.fn = func(args []string) (string, error) {
			switch {
			case slices.Contains(args, "list-sessions"), slices.Contains(args, "display-message"):
				return cut, nil
			case slices.Contains(args, "list-panes"):
				return strings.ReplaceAll("own:0:sleep::"+strings.TrimPrefix(cut, "own:"), ":", "\t"), nil
			}
			return answer(args)
		}
		if names, err := tm.listOwnSessionNames(); err != nil || !slices.Equal(names, []string{"own"}) {
			t.Errorf("row %q: listOwnSessionNames = %v, %v, want own", cut, names, err)
		}
		if err := tm.owner.require("own"); err != nil {
			t.Errorf("row %q: require = %v, want nil", cut, err)
		}
		state, err := (&tmuxFetcher{tm: tm}).FetchState(context.Background())
		if err != nil || !state.Sessions["own"].Running {
			t.Errorf("row %q: snapshot = %v, %v, want own running", cut, state.Sessions, err)
		}
	}
	tm, fe := ownerFakeServer("/cities/none")
	fe.fn = func([]string) (string, error) { return "ow\nother", nil }
	if names, err := tm.listOwnSessionNames(); err == nil {
		t.Errorf("rows without a name listed %v, want an error", names)
	}
	if state, err := (&tmuxFetcher{tm: tm}).FetchState(context.Background()); err == nil {
		t.Errorf("rows without a name gave snapshot %v, want an error", state.Sessions)
	}
}

// A loaded tmux can expand a whole row to nothing. The empty row still stands
// for a session, wherever in the listing it is.
func TestCityOwnerRowsLostWholeFailTheListing(t *testing.T) {
	const own, theirs = "own:42:$1:/cities/own:end\n", "theirs:42:$2:/cities/other:end\n"
	for _, printed := range []string{own + theirs, "\n", "\n" + theirs, own + "\n", own + "\n" + theirs} {
		whole := printed == own+theirs
		tm, fe := ownerFakeServer("/cities/none")
		answer := fe.fn
		fe.fn = func(args []string) (string, error) {
			switch {
			case slices.Contains(args, "list-sessions"):
				return commandOutput(args, printed), nil
			case slices.Contains(args, "list-panes"):
				rows := strings.ReplaceAll(printed, ":42:", ":0:sleep::42:")
				return commandOutput(args, strings.ReplaceAll(rows, ":", "\t")), nil
			}
			return answer(args)
		}
		names, err := tm.listOwnSessionNames()
		if whole != (err == nil) || (whole && !slices.Equal(names, []string{"own"})) {
			t.Errorf("listing %q named %v, %v; want own from a whole listing and an error from any other", printed, names, err)
		}
		state, err := (&tmuxFetcher{tm: tm}).FetchState(context.Background())
		if whole != (err == nil) || (whole && (len(state.Sessions) != 1 || !state.Sessions["own"].Running)) {
			t.Errorf("listing %q gave snapshot %v, %v; want own from a whole listing and an error from any other", printed, state.Sessions, err)
		}
	}

	tm, fe := ownerFakeServer("/cities/none")
	fe.fn = func(args []string) (string, error) { return commandOutput(args, ""), nil }
	if names, err := tm.listOwnSessionNames(); err != nil || len(names) != 0 {
		t.Errorf("a server without sessions listed %v, %v", names, err)
	}
	if state, err := (&tmuxFetcher{tm: tm}).FetchState(context.Background()); err != nil || len(state.Sessions) != 0 {
		t.Errorf("a server without sessions gave snapshot %v, %v", state.Sessions, err)
	}

	// The executor itself hands the empty row on.
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "tmux"), []byte("#!/bin/sh\necho\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	tm.exec = realExecutor{}
	if names, err := tm.listOwnSessionNames(); err == nil {
		t.Errorf("a tmux that printed one empty row listed %v, want an error", names)
	}
}

// A loaded tmux can lose the name of the option it is asked for, and calls the
// empty name invalid or ambiguous. A quiet read passes that off as an unmarked
// server, which holds a city out of its own socket or lets it into another's.
func TestCityOwnerServersMarkSurvivesALostName(t *testing.T) {
	other := t.TempDir()
	for _, tc := range []struct {
		name, mark, sessions string
		lost                 int
		as                   string
		want                 string
	}{
		{name: "its own server, a leftover on it", mark: "/cities/own", sessions: "theirs:42:$2:" + other + ":end", lost: 1, as: "invalid"},
		{name: "its own server, the lost name called ambiguous", mark: "/cities/own", sessions: "theirs:42:$2:" + other + ":end", lost: 1, as: "ambiguous"},
		{name: "another city's server, a leftover of its own on it", mark: other, sessions: "own:42:$1:/cities/own:end", lost: 1, as: "invalid", want: "in use by the city at " + other},
		{name: "a name lost every time", mark: "/cities/own", sessions: "theirs:42:$2:" + other + ":end", lost: 1000, as: "invalid", want: "reading who uses tmux socket"},
		{name: "no mark", sessions: "own:42:$1:/cities/own:end"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tm, fe := ownerFakeServer("/cities/none")
			answer, mark := fe.fn, tc.mark
			lostReads, lostSets := tc.lost, tc.lost
			fe.fn = func(args []string) (string, error) {
				reads, sets := slices.Contains(args, "show-options"), slices.Contains(args, "set-option")
				quiet := slices.ContainsFunc(args, func(a string) bool { return strings.HasPrefix(a, "-") && strings.Contains(a, "q") })
				lose := func(left *int) (string, error) {
					*left--
					if quiet {
						return "", nil
					}
					return "", errors.New("tmux -u: " + tc.as + " option:")
				}
				switch {
				case reads && lostReads > 0:
					return lose(&lostReads)
				case sets && lostSets > 0:
					return lose(&lostSets)
				case reads && mark == "" && !quiet:
					return "", errors.New("tmux -u: invalid option: " + serverCityOption)
				case reads:
					return mark, nil
				case sets:
					mark = args[len(args)-1]
					return "", nil
				case slices.Contains(args, "list-sessions"):
					return tc.sessions, nil
				}
				return answer(args)
			}
			err := tm.owner.checkServer(context.Background())
			if tc.want == "" && err != nil {
				t.Errorf("checkServer = %v, want nil", err)
			}
			if tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)) {
				t.Errorf("checkServer = %v, want an error with %q", err, tc.want)
			}
			if tc.lost > 1 {
				return
			}
			mark, lostReads = "", tc.lost
			if err := tm.owner.markServer(context.Background(), true); err != nil || mark != "/cities/own" {
				t.Errorf("markServer = %v and left mark %q, want /cities/own", err, mark)
			}
		})
	}
}

// A read of a session the city has just been seen to own asks nothing more.
func TestCityOwnerReadsCostNothingExtra(t *testing.T) {
	tm, fe := ownerFakeServer("/cities/none")
	p := NewProviderWithConfig(Config{SocketName: "x"})
	p.tm, p.cache = tm, NewStateCache(&tmuxFetcher{tm: tm}, 0)
	if _, err := p.ListRunning(""); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		if _, err := p.GetMeta("own", cityPathEnv); err != nil {
			t.Fatal(err)
		}
	}
	if got := callsWith(fe, "display-message"); got != 0 {
		t.Errorf("%d owner reads for a session just listed, want none", got)
	}
}

// The server's environment can hold either mark of another city, and a format
// prefers the first one it finds anywhere. The session's own mark still wins.
func TestCityOwnerServersMarkDoesNotHideTheSessionsOwn(t *testing.T) {
	tm, fe := ownerFakeServer("/cities/none")
	answer := fe.fn
	fe.fn = func(args []string) (string, error) {
		switch line := strings.Join(args, " "); {
		case strings.HasSuffix(line, "show-environment -g"):
			return ownerCityEnv + "=/cities/other", nil
		case slices.Contains(args, "list-sessions"):
			return "own:42:$1:/cities/other:end", nil
		}
		return answer(args)
	}
	if names, err := tm.listOwnSessionNames(); err != nil || !slices.Equal(names, []string{"own"}) {
		t.Errorf("listOwnSessionNames = %v, %v, want own", names, err)
	}
}

// What a listing showed is forgotten once the session is stopped, or a listing
// shows its name in another city's hands or not at all.
func TestCityOwnerForgetsASessionThatIsGone(t *testing.T) {
	for name, end := range map[string]func(p *Provider, fe *fakeExecutor){
		"stopped": func(p *Provider, _ *fakeExecutor) { _ = p.Stop("own") },
		"relisted": func(p *Provider, fe *fakeExecutor) {
			answer := fe.fn
			fe.fn = func(args []string) (string, error) {
				if slices.Contains(args, "list-sessions") {
					return "own:42:$9:/cities/other:end", nil
				}
				return answer(args)
			}
			_, _ = p.ListRunning("")
		},
		"gone": func(p *Provider, fe *fakeExecutor) {
			answer := fe.fn
			fe.fn = func(args []string) (string, error) {
				if slices.Contains(args, "list-sessions") {
					return "", nil
				}
				return answer(args)
			}
			_, _ = p.ListRunning("")
		},
	} {
		t.Run(name, func(t *testing.T) {
			tm, fe := ownerFakeServer("/cities/none")
			p := NewProviderWithConfig(Config{SocketName: "x"})
			p.tm, p.cache = tm, NewStateCache(&tmuxFetcher{tm: tm}, 0)
			if _, err := p.ListRunning(""); err != nil {
				t.Fatal(err)
			}
			end(p, fe)
			// Another city takes the name.
			answer := fe.fn
			fe.fn = func(args []string) (string, error) {
				if slices.Contains(args, "display-message") {
					return "own:42:$9:/cities/other:end", nil
				}
				return answer(args)
			}
			if env, err := p.GetAllEnvironment("own"); !errors.Is(err, runtime.ErrSessionNotFound) {
				t.Errorf("GetAllEnvironment = %v, %v, want an absent session", env, err)
			}
		})
	}
}

// A row that stays cut is answered from memory for the memory's own time only:
// the answer does not renew it.
func TestCityOwnerCutRowDoesNotRenewTheMemory(t *testing.T) {
	tm, fe := ownerFakeServer("/cities/none")
	if _, err := tm.listOwnSessionNames(); err != nil {
		t.Fatal(err)
	}
	shown := tm.owner.seenOwn["own"].Add(-ownSeenFor / 2)
	tm.owner.seenOwn["own"] = shown
	answer := fe.fn
	fe.fn = func(args []string) (string, error) {
		switch {
		case slices.Contains(args, "list-sessions"):
			return "own:", nil
		case slices.Contains(args, "list-panes"):
			return "own\t0\tsleep\t\t42", nil
		}
		return answer(args)
	}
	if names, err := tm.listOwnSessionNames(); err != nil || !slices.Equal(names, []string{"own"}) {
		t.Fatalf("listOwnSessionNames = %v, %v, want own", names, err)
	}
	if _, err := (&tmuxFetcher{tm: tm}).FetchState(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := tm.owner.seenOwn["own"]; !got.Equal(shown) {
		t.Errorf("a cut row moved the memory from %v to %v", shown, got)
	}
}

// The owner reads of a first listing are not cut off by the caller's short
// budget: a cut-off listing would show the city's own sessions as gone.
func TestCityOwnerFirstListingOutlivesTheCallersBudget(t *testing.T) {
	tm, fe := ownerFakeServer("/cities/own")
	answer := fe.fn
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	fe.fn = func(args []string) (string, error) {
		out, err := answer(args)
		if slices.Contains(args, "list-panes") {
			cancel()
		}
		return out, err
	}
	tm.exec = ctxExecutor{fe}
	state, err := (&tmuxFetcher{tm: tm}).FetchState(ctx)
	if err != nil || !state.Sessions["own"].Running {
		t.Errorf("snapshot = %v, %v, want own running", state.Sessions, err)
	}
	if !state.ProcessesAvailable {
		t.Error("the process snapshot ran on the spent budget of the listing")
	}
}

// ctxExecutor refuses a call whose context is over, as a real client would be
// killed.
type ctxExecutor struct{ *fakeExecutor }

func (e ctxExecutor) executeCtx(ctx context.Context, args []string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	return e.execute(args)
}

// Every verb leaves another city's session alone.
func TestCityOwnerGuardsEveryVerb(t *testing.T) {
	ctx := context.Background()
	text := runtime.TextContent("hello")
	for name, act := range map[string]func(p *Provider) error{
		"Stop":                 func(p *Provider) error { return p.Stop("theirs") },
		"Interrupt":            func(p *Provider) error { return p.Interrupt("theirs") },
		"SendKeys":             func(p *Provider) error { return p.SendKeys("theirs", "Enter") },
		"Nudge":                func(p *Provider) error { return p.Nudge("theirs", text) },
		"NudgeNow":             func(p *Provider) error { return p.NudgeNow("theirs", text) },
		"NudgeDelivered":       func(p *Provider) error { _, err := p.NudgeDelivered("theirs", text); return err },
		"ClearInput":           func(p *Provider) error { return p.ClearInput(ctx, "theirs", 0) },
		"ClearScrollback":      func(p *Provider) error { return p.ClearScrollback("theirs") },
		"SetMeta":              func(p *Provider) error { return p.SetMeta("theirs", "GC_DRAIN", "1") },
		"RemoveMeta":           func(p *Provider) error { return p.RemoveMeta("theirs", "GC_DRAIN") },
		"RunLive":              func(p *Provider) error { return p.RunLive("theirs", runtime.Config{SessionLive: []string{"true"}}) },
		"Relaunch":             func(p *Provider) error { return p.Relaunch(ctx, "theirs", runtime.Config{}) },
		"Respond":              func(p *Provider) error { return p.Respond("theirs", runtime.InteractionResponse{Action: "approve"}) },
		"ResetInterruptedTurn": func(p *Provider) error { return p.ResetInterruptedTurn(ctx, "theirs") },
		"DismissKnownDialogs":  func(p *Provider) error { return p.DismissKnownDialogs(ctx, "theirs", 0) },
		"ReleaseReservation":   func(p *Provider) error { return p.ReleaseNudgeReservation("theirs", "id", true) },
		"Peek":                 func(p *Provider) error { _, err := p.Peek("theirs", 10); return err },
		"GetMeta":              func(p *Provider) error { _, err := p.GetMeta("theirs", "GC_DRAIN"); return err },
		"GetAllEnvironment":    func(p *Provider) error { _, err := p.GetAllEnvironment("theirs"); return err },
		"Pending":              func(p *Provider) error { _, err := p.Pending("theirs"); return err },
		"GetLastActivity":      func(p *Provider) error { _, err := p.GetLastActivity("theirs"); return err },
		"SnapshotIdle":         func(p *Provider) error { _, err := p.SnapshotIdle("theirs"); return err },
		"WaitForIdle":          func(p *Provider) error { return p.WaitForIdle(ctx, "theirs", 0) },
		"SessionRoster":        func(p *Provider) error { _, err := p.SessionRoster(); return err },
		"WaitForInterrupt":     func(p *Provider) error { return p.WaitForInterruptBoundary(ctx, "theirs", time.Time{}, 0) },
		"IsAttached":           func(p *Provider) error { p.IsAttached("theirs"); return nil },
		"Attach":               func(p *Provider) error { return p.Attach("theirs") },
	} {
		t.Run(name, func(t *testing.T) {
			tm, fe := ownerFakeServer("")
			p := NewProviderWithConfig(Config{SocketName: "x"})
			p.tm, p.cache = tm, NewStateCache(&tmuxFetcher{tm: tm}, 0)
			err := act(p)
			if err != nil && !errors.Is(err, runtime.ErrSessionNotFound) {
				t.Errorf("error = %v, want nil or an absent session", err)
			}
			// RunLive's commands run beside tmux, so only its error shows that
			// they were not run.
			if name == "RunLive" && err == nil {
				t.Error("RunLive ran its commands for another city's session")
			}
			for _, call := range fe.calls {
				line := strings.Join(call, " ")
				if strings.Contains(line, "theirs") && !strings.Contains(line, "display-message") {
					t.Errorf("tmux was sent %q for another city's session", line)
				}
			}
		})
	}
}
