package overlay

import (
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/gastownhall/gascity/internal/pathutil"
	"github.com/gastownhall/gascity/internal/shellquote"
	"mvdan.cc/sh/v3/syntax"
)

// gcLaunch is what gc writes before a call of its own in a hook file, or has written in
// an earlier release: the folders it adds to PATH, with Cursor's line for bd, the guard
// of GC_BIN, the two variables of a managed start and the program.
var gcLaunch = regexp.MustCompile(`^(?:export PATH="(?:\$HOME/go/bin:\$HOME/\.local/bin:\$PATH|\$HOME/\.local/bin:\$HOME/go/bin:\$PATH|\$PATH:\$HOME/go/bin:\$HOME/\.local/bin)"` +
	`(?: && |; if \[ -n "\$\{BD_BIN:-\}" \]; then export PATH="\$\{BD_BIN%/\*\}:\$PATH"; fi; ))?` +
	`(?:` + regexp.QuoteMeta(GCBinGuard) + `)?` +
	`(?:GC_MANAGED_SESSION_HOOK=1 GC_HOOK_EVENT_NAME=(\w+) )?` +
	`(?:gc|"\$\{GC_BIN:?-gc\}")[ \t]`)

// gcPromptLimit is the time limit gc puts around the calls of its prompt hooks.
const gcPromptLimit = `hook run --timeout 15s --timeout-exit-code 0 -- `

// gcCall is a call of gc that a hook makes.
type gcCall struct {
	arguments string // each quoted in one way, whatever way the hook quotes them
	written   string // as the hook has them
}

// gcShips has the first words of the calls that the hook files of gc make or have made.
var gcShips = regexp.MustCompile(`^(?:prime|handoff|nudge drain|mail check|hook)(?: |$)`)

// isShipped reports whether the call is one that gc's own hook files make.
func (c gcCall) isShipped() bool { return gcShips.MatchString(c.arguments) }

// isPrime reports whether the call is the one that gives a session its instructions.
func (c gcCall) isPrime() bool {
	return c.arguments == "prime" || strings.HasPrefix(c.arguments, "prime ")
}

// GCCall returns the arguments of the call of gc that a hook command under event makes,
// if gc's own words lead up to it and nothing but plain arguments follows. Two commands
// with the same arguments make the same call, however each finds the program and quotes
// its words.
//
// Left out is what goes without saying: a --city that names city, the city of the
// session, and the time limit around the two calls of the prompt hooks. Any other --city
// is an argument, and so is every one when city is "". A time limit around another call
// is one too: that call runs in another way.
func GCCall(event, command, city string) (string, bool) {
	call, ok := parseGCCall(event, command, city)
	return call.arguments, ok
}

func parseGCCall(event, command, city string) (gcCall, bool) {
	launch := gcLaunch.FindStringSubmatch(command)
	if launch == nil {
		return gcCall{}, false
	}
	written := command[len(launch[0]):]
	arguments, ok := plainArguments(written)
	if !ok || len(arguments) == 0 {
		return gcCall{}, false
	}
	target, called := cityTarget(arguments)
	if len(called) == 0 {
		return gcCall{arguments: shellquote.Join(arguments), written: written}, launch[1] == ""
	}
	// gc marks only its own start, and for the event the hook stands under.
	if marked := launch[1]; marked != "" && (marked != event || called[0] != "prime") {
		return gcCall{}, false
	}
	if filepath.IsAbs(target) && filepath.IsAbs(city) && pathutil.SamePath(target, city) {
		arguments = called
		written = strings.TrimPrefix(written, "--city "+shellquote.Quote(target)+" ")
	}
	if limit := strings.Fields(gcPromptLimit); len(arguments) >= len(limit)+3 && slices.Equal(arguments[:len(limit)], limit) {
		switch rest := arguments[len(limit):]; strings.Join(rest[:3], " ") {
		case "nudge drain --inject", "mail check --inject":
			arguments = rest
			written = strings.TrimPrefix(written, gcPromptLimit)
		}
	}
	return gcCall{arguments: shellquote.Join(arguments), written: written}, true
}

// cityTarget returns the city that arguments of gc name, in either form of the option, or
// "", and the arguments without it. What follows a "--" is not for gc itself.
func cityTarget(arguments []string) (city string, rest []string) {
	for i, argument := range arguments {
		if argument == "--" {
			break
		}
		if argument == "--city" && i+1 < len(arguments) {
			return arguments[i+1], slices.Concat(arguments[:i], arguments[i+2:])
		}
		if city, ok := strings.CutPrefix(argument, "--city="); ok {
			return city, slices.Concat(arguments[:i], arguments[i+1:])
		}
	}
	return "", arguments
}

// plainArguments returns the arguments a shell takes from text, if it does nothing with
// them but take the quotes off: no variable, pattern, redirection or second command.
func plainArguments(text string) ([]string, bool) {
	// The word before them keeps the first from being read as an assignment or a keyword.
	file, err := syntax.NewParser(syntax.Variant(syntax.LangPOSIX)).Parse(strings.NewReader("gc "+text), "")
	if err != nil || len(file.Stmts) != 1 {
		return nil, false
	}
	stmt := file.Stmts[0]
	call, ok := stmt.Cmd.(*syntax.CallExpr)
	if !ok || stmt.Background || stmt.Negated || len(stmt.Redirs) > 0 {
		return nil, false
	}
	var arguments []string
	for _, word := range call.Args[1:] {
		argument, ok := plainWord(word.Parts)
		if !ok {
			return nil, false
		}
		arguments = append(arguments, argument)
	}
	return arguments, true
}

func plainWord(parts []syntax.WordPart) (string, bool) {
	var word strings.Builder
	for _, part := range parts {
		switch part := part.(type) {
		case *syntax.SglQuoted:
			word.WriteString(part.Value)
		case *syntax.DblQuoted:
			for _, inner := range part.Parts {
				text, ok := inner.(*syntax.Lit)
				if !ok || strings.Contains(text.Value, `\`) {
					return "", false
				}
				word.WriteString(text.Value)
			}
		case *syntax.Lit:
			if strings.ContainsAny(part.Value, `\*?[]{}~`) {
				return "", false
			}
			word.WriteString(part.Value)
		default:
			return "", false
		}
	}
	return word.String(), true
}
