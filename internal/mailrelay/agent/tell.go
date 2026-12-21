package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"time"
)

// gcTimeout bounds each gc command the agent runs.
const gcTimeout = 45 * time.Second

// maxTellText bounds the gc failure quoted in the agent's log.
const maxTellText = 200

// maxGCAnswer bounds the answer the agent reads from gc's standard output.
const maxGCAnswer = 16 << 10

// humanRecipient is gc's own mailbox for the person at the city; it has no
// session to tell.
const humanRecipient = "human"

// Runner runs the gc program with arguments and returns its standard output;
// a non-nil error is a failure.
type Runner interface {
	Run(ctx context.Context, args ...string) ([]byte, error)
}

// execRunner runs gc as a bounded child process, in the agent's working
// folder and environment, so gc finds the city as it does for any command
// run there. Its standard output, read up to maxGCAnswer bytes, is the
// command's answer; its standard error is not kept.
type execRunner struct{ path string }

func (r execRunner) Run(ctx context.Context, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, gcTimeout)
	defer cancel()
	var out bytes.Buffer
	cmd := exec.CommandContext(ctx, r.path, args...)
	cmd.Stdout = &limitedWriter{w: &out, left: maxGCAnswer}
	cmd.WaitDelay = 5 * time.Second
	err := cmd.Run()
	return out.Bytes(), err
}

// limitedWriter keeps the first bytes written to it and drops the rest, so a
// child that writes too much is not stalled on a full pipe.
type limitedWriter struct {
	w    io.Writer
	left int
}

// Write keeps what still fits and reports every byte written.
func (l *limitedWriter) Write(p []byte) (int, error) {
	if l.left > 0 {
		keep := p[:min(len(p), l.left)]
		if _, err := l.w.Write(keep); err != nil {
			return 0, err
		}
		l.left -= len(keep)
	}
	return len(p), nil
}

// errNoMailID is why a recipient is not told of a filing the city answered
// without the mail's id: there is no stored mail for gc to judge the turn by.
var errNoMailID = errors.New("the city did not name the filed mail")

// notice names one filed mail for its recipient.
type notice struct {
	// recipient is the recipient as the city resolved it.
	recipient string
	// peer is the city whose pinned signing key verified the mail.
	peer string
	// mailID is the city's message id.
	mailID string
}

// How the recipient was told, as gc mail notify answers it.
const (
	// toldNone: the mail is for human, who has no session to tell.
	toldNone = "none"
	// toldAsked: the city's wake policy asked for the recipient's turn.
	toldAsked = "asked"
	// toldDeclined: the city's wake policy declined the turn by its own rules.
	toldDeclined = "declined"
)

// notifyAnswer is the part of gc mail notify's JSON answer the agent reads:
// the outcome and reason of a success, the error of a failure.
type notifyAnswer struct {
	OK      bool   `json:"ok"`
	Outcome string `json:"outcome"`
	Reason  string `json:"reason"`
	Error   struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

// tell asks gc for the recipient's turn by the receiving city's own wake
// policy, with the peer city that signed the mail as the sender, never human
// and never the sender the mail writes. The recipient's mail_wake_from must
// name city:<peer>. An empty list declines the request. It returns gc's typed
// answer: asked, or declined with the policy's reason. A decline is not a
// failure; the mail stays filed either way. The command carries no subject
// and no sender name.
func tell(ctx context.Context, gc Runner, n notice) (outcome, reason string, err error) {
	if n.recipient == humanRecipient {
		return toldNone, "", nil
	}
	if n.mailID == "" {
		return "", "", errNoMailID
	}
	out, err := gc.Run(ctx, "mail", "notify", "--json", "--require-listed", "--peer="+n.peer, "--", n.mailID)
	var answer notifyAnswer
	parsed := json.Unmarshal(bytes.TrimSpace(out), &answer) == nil
	if err != nil {
		failure := fmt.Errorf("notify=%q", truncate(err.Error()))
		if parsed && !answer.OK && answer.Error.Message != "" {
			failure = fmt.Errorf("%w error=%q", failure, truncate(answer.Error.Message))
		}
		return "", "", failure
	}
	if !parsed || !answer.OK {
		return "", "", errors.New(`notify="gc answered no result"`)
	}
	switch answer.Outcome {
	case toldAsked, toldDeclined:
		return answer.Outcome, truncate(answer.Reason), nil
	}
	return "", "", fmt.Errorf("notify=%q", "gc answered the outcome "+truncate(answer.Outcome))
}

// truncate bounds gc's text quoted in the agent's log to maxTellText runes.
func truncate(s string) string {
	r := []rune(s)
	if len(r) <= maxTellText {
		return s
	}
	return string(r[:maxTellText]) + "..."
}
