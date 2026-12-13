package agent

import (
	"strings"

	"github.com/gastownhall/gascity/internal/mail"
	"github.com/gastownhall/gascity/internal/mailrelay/envelope"
)

// contentRule is one way a mail's text is unfit to file.
type contentRule struct {
	name string // for a log line
	text string // for an error
}

// The sender's name is printed wherever the mail is listed, so it must be
// text and not a command to a terminal.
var ruleSenderControl = contentRule{"sender-control-character", "the sender name holds a control character"}

// unfitText returns the first rule a received mail's text breaks.
func unfitText(m envelope.Mail) (contentRule, bool) {
	return contentViolation(m.From, mail.CheckText(m.Subject, m.Body))
}

func contentViolation(from string, violation *mail.TextViolation) (contentRule, bool) {
	if violation != nil {
		return contentRule{violation.Code, violation.Detail}, true
	}
	if strings.ContainsFunc(from, controlCharacter) {
		return ruleSenderControl, true
	}
	return contentRule{}, false
}

// controlCharacter reports a C0 or C1 control, DEL, or a line or paragraph
// separator.
func controlCharacter(r rune) bool {
	return r < 0x20 || (r >= 0x7f && r <= 0x9f) || r == '\u2028' || r == '\u2029'
}
