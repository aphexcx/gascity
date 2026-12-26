package runtime

import (
	"regexp"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// PeekView separates an input suggestion from a terminal capture. Text is the
// human-readable, tagged view; Output omits suggestions and preserves newlines.
type PeekView struct {
	Text       string
	Output     string
	Suggestion string
}

var terminalSGR = regexp.MustCompile(`\x1b\[[0-9;:]*m`)

func stripTerminalSGR(text string) string {
	return terminalSGR.ReplaceAllString(text, "")
}

// terminalText retains the style of each byte. A truncated escape makes
// the capture unusable for input inspection, even if the prefix looks empty.
func terminalText(capture string) (string, []sgrStyle, bool) {
	var plain strings.Builder
	var styles []sgrStyle
	var style sgrStyle
	appendText := func(text string) {
		plain.WriteString(text)
		for range len(text) {
			styles = append(styles, style)
		}
	}
	for len(capture) > 0 {
		esc := strings.IndexByte(capture, 0x1b)
		if esc < 0 {
			appendText(capture)
			break
		}
		appendText(capture[:esc])
		size, parameters, sgr := terminalEscape(capture[esc:])
		if size == 0 {
			return plain.String(), styles, false
		}
		if sgr {
			style = style.apply(parameters)
		}
		capture = capture[esc+size:]
	}
	return plain.String(), styles, true
}

// terminalEscape measures the escape sequence that s starts with. It reports
// the parameters when the sequence is SGR. Size zero signals an incomplete
// sequence. A CSI cannot continue into another escape or another row.
func terminalEscape(s string) (size int, parameters string, sgr bool) {
	if len(s) < 2 {
		return 0, "", false
	}
	switch s[1] {
	case '[': // CSI: parameter and intermediate bytes, then a final byte.
		end := 2
		for end < len(s) && s[end] >= 0x20 && s[end] <= 0x3f {
			end++
		}
		if end == len(s) || s[end] < 0x40 || s[end] > 0x7e {
			return 0, "", false
		}
		parameters = s[2:end]
		return end + 1, parameters, s[end] == 'm' && strings.Trim(parameters, "0123456789;:") == ""
	case ']': // OSC: ends with BEL or ST (ESC \).
		for end := 2; end < len(s); end++ {
			if s[end] == 0x07 {
				return end + 1, "", false
			}
			if s[end] == 0x1b && end+1 < len(s) && s[end+1] == '\\' {
				return end + 2, "", false
			}
			if s[end] == 0x1b || s[end] == '\n' {
				return 0, "", false
			}
		}
		return 0, "", false
	default:
		return 2, "", false
	}
}

// markComposerHint labels likely hints for display only. Peek has no cursor
// coordinates, so its labels cannot establish that the input buffer is empty.
func markComposerHint(text string, styles []sgrStyle) {
	start, end, ok := framedComposerBounds(text)
	if !ok {
		return
	}
	first, hint := -1, false
	for offset, char := range text[start:end] {
		if unicode.IsSpace(char) {
			continue
		}
		i := start + offset
		if first < 0 {
			first = i
			if styles[i].inverse && !styles[i].faint {
				continue
			}
		}
		if !styles[i].faint && !styles[i].grey || styles[i].inverse {
			return
		}
		hint = true
	}
	if !hint {
		return
	}
	for i := first; i < end; i++ {
		styles[i].faint = true
	}
}

// ComposerInputText retains ambiguous input when no separate cursor reading
// is available. An incomplete capture has no observable prompt.
func ComposerInputText(capture string) string {
	text, _ := ComposerHintCandidate(capture)
	return text
}

// ComposerHintCandidate returns input text and the zero-based row of a hint
// that still needs cursor confirmation, or -1 if no probe is needed.
func ComposerHintCandidate(capture string) (string, int) {
	text, styles, complete := terminalText(capture)
	if !complete {
		return "", -1
	}
	if start, end, ok := framedComposerBounds(text); ok {
		// Exactly one prompt separator and one input row. A joined tmux
		// capture must also pass this check on the physical screen.
		_, size := utf8.DecodeRuneInString(text[start:])
		first := start + size
		line, run := text[first:end-1], styles[first:end-1]
		if strings.HasSuffix(text[:start], "\n❯") && hintRun(line, run) {
			// These two busy prompts paint their own cursor over the
			// initial letter, then reset to plain faint for the whole
			// suffix. A terminal cursor probe can miss that drawn caret.
			// Add new busy labels here only after verifying that rendering.
			label := strings.TrimRight(line, " ")
			if (label == "Press up to edit queued messages" || label == "Try a different task") &&
				run[0].inverse && !run[0].faint && run[1] == (sgrStyle{faint: true}) {
				return text[:first] + text[end-1:], -1
			}
			return text, strings.Count(text[:start], "\n")
		}
	}
	// The Codex placeholder is a faint run above a blank row and its footer
	// or, since CLI 0.177, between the two borders of a frame. Keep faint
	// drafts in Claude's framed prompts intact.
	if start := strings.LastIndex("\n"+text, "\n› "); start >= 0 {
		first := start + len("› ")
		line, rest, _ := strings.Cut(text[first:], "\n")
		below, footer, ok := strings.Cut(rest, "\n")
		closed := ok && strings.TrimSpace(below) == "" && strings.TrimSpace(footer) != ""
		if composerBorder(below) {
			above := strings.TrimSuffix(text[:start], "\n")
			closed = composerBorder(above[strings.LastIndexByte(above, '\n')+1:])
		}
		if closed && line != "" && styles[first].faint && hintRun(line, styles[first:first+len(line)]) {
			return text, strings.Count(text[:start], "\n")
		}
	}
	return text, -1
}

// A placeholder starts at the first input cell and occupies one uniform
// run, optionally with its first rune under the inverse video cursor.
func hintRun(line string, styles []sgrStyle) bool {
	// -J preserves unstyled right padding up to the pane width.
	for len(line) > 0 && line[len(line)-1] == ' ' && styles[len(line)-1] == (sgrStyle{}) {
		line, styles = line[:len(line)-1], styles[:len(line)-1]
	}
	if line == "" || strings.TrimSpace(line) != line || strings.ContainsAny(line, "\n\r\t") ||
		strings.Contains(line, "[Pasted text #") {
		return false
	}
	first := styles[0]
	if first.inverse {
		_, size := utf8.DecodeRuneInString(line)
		styles = styles[size:]
	}
	if len(styles) == 0 || styles[0].inverse {
		return false
	}
	for _, style := range styles[1:] {
		if style != styles[0] {
			return false
		}
	}
	s := styles[0]
	if s.faint {
		return s.foreground == defaultForeground
	}
	switch s.foreground {
	case suggestionForeground:
		return true
	case lightGreyForeground, brightBlackForeground:
		// A light-theme suggestion has an inverse first cell and an
		// RGB (95,95,95) suffix. Accepting it leaves the suffix plain.
		if s.foreground == lightGreyForeground && first == (sgrStyle{inverse: true}) {
			return true
		}
		return strings.HasPrefix(line, "Try \"") && strings.HasSuffix(line, "\"")
	}
	return false
}

// RenderPeek labels faint text in the final framed Claude input box. Faint
// output elsewhere remains ordinary text. Grey foreground is a suggestion only
// as the whole input of that box (markComposerHint): the prompt marker,
// borders and status text also use grey. An inverse cursor over the first
// character of an otherwise faint or grey placeholder belongs to that
// suggestion too.
func RenderPeek(capture string) PeekView {
	text, styles, _ := terminalText(capture)
	markComposerHint(text, styles)
	view := PeekView{Text: text, Output: text}
	start, end, ok := framedComposerBounds(text)
	if !ok {
		return view
	}
	var output, tagged, suggestion strings.Builder
	output.WriteString(text[:start])
	tagged.WriteString(text[:start])
	lastSuggestionLine := -1
	line := 0
	for i := start; i < end; {
		if text[i] == '\n' {
			output.WriteByte('\n')
			tagged.WriteByte('\n')
			line++
			i++
			continue
		}
		runEnd := i + 1
		for runEnd < end && text[runEnd] != '\n' && styles[runEnd].faint == styles[i].faint {
			runEnd++
		}
		run := text[i:runEnd]
		if styles[i].faint && strings.TrimSpace(run) != "" {
			if lastSuggestionLine >= 0 && lastSuggestionLine != line {
				suggestion.WriteByte('\n')
			}
			suggestion.WriteString(run)
			lastSuggestionLine = line
			tagged.WriteString("[suggestion] ")
		} else {
			output.WriteString(run)
		}
		tagged.WriteString(run)
		i = runEnd
	}
	output.WriteString(text[end:])
	tagged.WriteString(text[end:])
	view.Output = output.String()
	view.Text = tagged.String()
	view.Suggestion = strings.TrimSpace(suggestion.String())
	return view
}

// composerBorder reports whether line is a border of the frame that Claude
// Code and Codex draw around their input.
func composerBorder(line string) bool {
	border := strings.TrimSpace(line)
	return len([]rune(border)) >= 4 && strings.Trim(border, "─") == ""
}

func framedComposerBounds(text string) (start, end int, ok bool) {
	lines := strings.Split(text, "\n")
	starts := make([]int, len(lines))
	top, bottom := -1, -1
	for i, line := range lines {
		if i > 0 {
			starts[i] = starts[i-1] + len(lines[i-1]) + 1
		}
		if composerBorder(line) {
			top, bottom = bottom, i
		}
	}
	if top < 0 || bottom <= top+1 {
		return 0, 0, false
	}
	input := strings.TrimLeft(lines[top+1], " \t")
	rest, ok := strings.CutPrefix(input, "❯")
	if !ok || (!strings.HasPrefix(rest, " ") && !strings.HasPrefix(rest, "\u00a0")) {
		return 0, 0, false
	}
	return starts[top+1] + len(lines[top+1]) - len(rest), starts[bottom], true
}

// The observed suggestion and light-theme placeholder colors are a much
// smaller set than the greys used to label text in a peek.
type foreground uint8

const (
	defaultForeground foreground = iota
	otherForeground
	suggestionForeground
	brightBlackForeground
	lightGreyForeground
)

type sgrStyle struct {
	faint, inverse, grey bool
	foreground           foreground
}

// apply returns the style after the SGR parameters.
func (s sgrStyle) apply(parameters string) sgrStyle {
	parts := strings.Split(parameters, ";")
	for i := 0; i < len(parts); i++ {
		code, sub, colon := strings.Cut(parts[i], ":")
		switch code {
		case "", "0":
			s = sgrStyle{}
		case "2":
			s.faint = true
		case "22":
			s.faint = false
		case "7":
			s.inverse = true
		case "27":
			s.inverse = false
		case "39":
			s.foreground, s.grey = defaultForeground, false
		case "90":
			s.foreground, s.grey = brightBlackForeground, true
		case "38", "48", "58":
			payload := parts[i+1:]
			if colon {
				payload = strings.Split(sub, ":")
				// ISO 8613-6 permits a color-space slot before RGB.
				if len(payload) == 5 && payload[0] == "2" {
					payload = []string{"2", payload[2], payload[3], payload[4]}
				}
			}
			grey, consumed := extendedColorIsGrey(payload)
			if !colon {
				i += consumed
			}
			if code == "38" {
				s.foreground, s.grey = otherForeground, grey
				if consumed == 2 && payload[0] == "5" && payload[1] == "240" {
					s.foreground = suggestionForeground
				} else if consumed == 4 && grey && payload[1] == "95" {
					s.foreground = lightGreyForeground
				}
			}
		default:
			if n, err := strconv.Atoi(code); err == nil && (30 <= n && n <= 37 || 91 <= n && n <= 97) {
				s.foreground, s.grey = otherForeground, false
			}
		}
	}
	return s
}

// Grey levels: an equal-channel color between these bounds is grey. Darker
// and lighter ones are the black and white a theme may draw ordinary text in.
const (
	minGreyLevel = 32
	maxGreyLevel = 223
)

// extendedColorIsGrey reads the payload after 38, 48 or 58 (5;n or 2;r;g;b)
// and reports whether that color is a grey, and how many parameters it took.
// A grey is bright black, the grey diagonal of the 256-color cube, a grey of
// its ramp, or an RGB color with equal channels, each between minGreyLevel
// and maxGreyLevel.
func extendedColorIsGrey(payload []string) (bool, int) {
	if len(payload) == 0 {
		return false, 0
	}
	isGreyLevel := func(level int) bool { return minGreyLevel <= level && level <= maxGreyLevel }
	switch payload[0] {
	case "5":
		if len(payload) < 2 {
			return false, len(payload)
		}
		n, err := strconv.Atoi(payload[1])
		if err != nil {
			return false, 2
		}
		switch {
		case n == 8: // bright black
			return true, 2
		case 16 <= n && n <= 231 && (n-16)%43 == 0: // the cube's grey diagonal
			step := (n - 16) / 43
			return step > 0 && isGreyLevel(55+40*step), 2
		case 232 <= n && n <= 255: // the grey ramp
			return isGreyLevel(8 + 10*(n-232)), 2
		}
		return false, 2
	case "2":
		if len(payload) < 4 {
			return false, len(payload)
		}
		r, errR := strconv.Atoi(payload[1])
		g, errG := strconv.Atoi(payload[2])
		b, errB := strconv.Atoi(payload[3])
		return errR == nil && errG == nil && errB == nil && r == g && g == b && isGreyLevel(r), 4
	}
	return false, 0
}
