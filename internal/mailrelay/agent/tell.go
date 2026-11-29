package agent

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"time"
)

// gcTimeout bounds each gc command the agent runs.
const gcTimeout = 45 * time.Second

// maxTellText bounds the gc failure quoted in the agent's log.
const maxTellText = 200

// humanRecipient is gc's own mailbox for the person at the city; it has no
// session to tell.
const humanRecipient = "human"

// Runner runs the gc program with arguments; a non-nil error is a failure.
type Runner interface {
	Run(ctx context.Context, args ...string) error
}

// execRunner runs gc as a bounded child process, in the agent's working
// folder and environment, so gc finds the city as it does for any command
// run there. gc's output is not kept.
type execRunner struct{ path string }

func (r execRunner) Run(ctx context.Context, args ...string) error {
	ctx, cancel := context.WithTimeout(ctx, gcTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, r.path, args...)
	cmd.WaitDelay = 5 * time.Second
	return cmd.Run()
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

// tell asks gc for the recipient's turn by the receiving city's own wake
// policy, with the peer city that signed the mail as the sender, never human
// and never the sender the mail writes: a recipient with a mail_wake_from
// list is woken only when the list names city:<peer>. A turn the policy
// declines is not a failure; the mail stays filed either way. The command
// carries no subject and no sender name. It returns how the recipient was
// told.
func tell(ctx context.Context, gc Runner, n notice) (string, error) {
	if n.recipient == humanRecipient {
		return "none", nil
	}
	if n.mailID == "" {
		return "", errNoMailID
	}
	if err := gc.Run(ctx, "mail", "notify", "--peer="+n.peer, "--", n.mailID); err != nil {
		return "", fmt.Errorf("notify=%q", truncate(err.Error(), maxTellText))
	}
	return "wake-policy", nil
}

func truncate(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "..."
}
