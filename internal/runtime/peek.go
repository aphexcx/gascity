package runtime

import (
	"regexp"
	"strconv"
	"strings"
	"unicode"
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

// terminalTextAndFaint returns the text of a capture taken with escapes
// (capture-pane -e) and, per byte, whether it is drawn as a hint: faint, or
// the whole input of the framed composer drawn in a hint style (see
// markComposerHint). Every escape sequence is zero-width: SGR styles the text
// after it, and the others (an OSC 8 hyperlink, any other CSI) are dropped.
func terminalTextAndFaint(capture string) (string, []bool) {
	var plain strings.Builder
	var faint, inverse, grey []bool
	var style sgrStyle
	appendText := func(text string) {
		plain.WriteString(text)
		for range len(text) {
			faint = append(faint, style.faint)
			inverse = append(inverse, style.inverse)
			grey = append(grey, style.grey)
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
		if sgr {
			style = style.apply(parameters)
		}
		capture = capture[esc+size:]
	}
	text := plain.String()
	markComposerHint(text, faint, inverse, grey)
	return text, faint
}

// terminalEscape measures the escape sequence that s starts with. It reports
// the parameters when the sequence is SGR. An unterminated sequence runs to
// the end of s.
func terminalEscape(s string) (size int, parameters string, sgr bool) {
	if len(s) < 2 {
		return len(s), "", false
	}
	switch s[1] {
	case '[': // CSI: parameter and intermediate bytes, then a final byte.
		end := 2
		for end < len(s) && (s[end] < 0x40 || s[end] > 0x7e) {
			end++
		}
		if end == len(s) {
			return len(s), "", false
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
		}
		return len(s), "", false
	default:
		return 2, "", false
	}
}

// markComposerHint marks the hint Claude Code draws in an empty input box as
// faint, whatever style draws it. Claude Code draws its placeholder and its
// prompt suggestion only while the input is empty, faint on some themes and
// versions and in a grey foreground on others (2.1.353: 38;5;240 for a
// suggestion, 38;2;95;95;95 or 90 for the placeholder of a light theme), and
// draws typed input in the default foreground. So the input of the final
// framed composer is a hint when every visible character of it is faint or
// grey and not inverse, but for an inverse cursor over its first character.
// Typed text, a typed token Claude highlights in color, a collapsed paste and
// a cursor within a typed draft all stay input.
func markComposerHint(text string, faint, inverse, grey []bool) {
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
			if inverse[i] && !faint[i] {
				continue
			}
		}
		if !faint[i] && !grey[i] || inverse[i] {
			return
		}
		hint = true
	}
	if !hint {
		return
	}
	for i := first; i < end; i++ {
		faint[i] = true
	}
}

// ComposerInputText removes terminal escapes and hint text (faint text, and a
// hint in the composer: see markComposerHint) for input inspection. Callers
// must locate the live composer in the result; this is not a transcript
// renderer, since faint output outside the composer is omitted too.
func ComposerInputText(capture string) string {
	text, faint := terminalTextAndFaint(capture)
	var input strings.Builder
	for i := range len(text) {
		if !faint[i] || text[i] == '\n' {
			input.WriteByte(text[i])
		}
	}
	return input.String()
}

// RenderPeek labels faint text in the final framed Claude input box. Faint
// output elsewhere remains ordinary text. Grey foreground is a suggestion only
// as the whole input of that box (markComposerHint): the prompt marker,
// borders and status text also use grey. An inverse cursor over the first
// character of an otherwise faint or grey placeholder belongs to that
// suggestion too.
func RenderPeek(capture string) PeekView {
	text, faint := terminalTextAndFaint(capture)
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
		for runEnd < end && text[runEnd] != '\n' && faint[runEnd] == faint[i] {
			runEnd++
		}
		run := text[i:runEnd]
		if faint[i] && strings.TrimSpace(run) != "" {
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

func framedComposerBounds(text string) (start, end int, ok bool) {
	lines := strings.Split(text, "\n")
	starts := make([]int, len(lines))
	top, bottom := -1, -1
	for i, line := range lines {
		if i > 0 {
			starts[i] = starts[i-1] + len(lines[i-1]) + 1
		}
		border := strings.TrimSpace(line)
		if len([]rune(border)) >= 4 && strings.Trim(border, "─") == "" {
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

// sgrStyle is the part of a terminal's text style that tells a hint from
// input: the faint and inverse attributes, and whether the foreground is grey.
type sgrStyle struct {
	faint, inverse, grey bool
}

// apply returns the style after the SGR parameters.
func (s sgrStyle) apply(parameters string) sgrStyle {
	parts := strings.Split(parameters, ";")
	for i := 0; i < len(parts); i++ {
		switch parts[i] {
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
			s.grey = false
		case "90":
			s.grey = true
		case "38":
			var consumed int
			s.grey, consumed = extendedColorIsGrey(parts[i+1:])
			i += consumed
		case "48", "58":
			// Extended-color payloads are not independent SGR attributes.
			_, consumed := extendedColorIsGrey(parts[i+1:])
			i += consumed
		default:
			if n, err := strconv.Atoi(parts[i]); err == nil && (30 <= n && n <= 37 || 91 <= n && n <= 97) {
				s.grey = false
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
