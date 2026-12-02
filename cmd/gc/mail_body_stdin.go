package main

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"syscall"
	"time"

	"golang.org/x/term"
)

// The body-taking mail verbs (send, reply) take a body from -m, from the
// words after the address, or, only when asked with -m -, from standard input.
// They never read standard input unasked. An agent's standard input is usually
// a pipe that stays open and never carries a byte. A pipe whose writer has not
// written yet looks exactly like that until gc waits for it, so reading
// standard input unasked would either block or take the body only some of the
// time. Instead, a verb given no body that sees bytes already waiting on
// standard input refuses and names -m -, and -m - itself waits only a bounded
// time for each piece of input.

// mailBodyFromStdin is the -m value that reads the body from standard input.
const mailBodyFromStdin = "-"

// mailStdinBodyMaxBytes caps a body read with -m - at 1 MiB, the bound gc
// already puts on hook stdin.
const mailStdinBodyMaxBytes = 1 << 20

// mailStdin is the standard input the body-taking mail verbs inspect and read.
// Tests replace it.
var mailStdin = func() *os.File { return os.Stdin }

// mailStdinBodyIdleWait bounds each wait for standard input under -m -. A
// writer that sends nothing more and does not close within it fails the
// verb instead of hanging it. Tests shorten it.
var mailStdinBodyIdleWait = 5 * time.Second

var (
	errMailStdinIdle     = errors.New("standard input stayed open and sent nothing more")
	errMailStdinTooLarge = errors.New("standard input holds more than the body limit")
	errMailReplyNoBody   = errors.New(`the reply has no body; nothing sent. Use: gc mail reply <id> -m "<body>" (several lines: -m - <<'EOF')`)
)

// mailBodyInput is how a body-taking mail verb was given its body.
type mailBodyInput struct {
	// verb prefixes every refusal, e.g. "gc mail reply".
	verb string
	// stdinForm is the verb's -m - here-document line, shown in refusals.
	stdinForm string
	// message is the -m value.
	message string
	// messageSet reports that -m appeared on the command line, even as -m "".
	messageSet bool
	// bodyWords reports that words on the command line carry the body.
	bodyWords bool
}

// resolve returns the -m value the verb runs with: for -m -, the body read
// from stdin; otherwise message unchanged. It refuses a verb given no body
// while bytes wait on stdin, and a -m - that finds no body.
func (in mailBodyInput) resolve(stdin *os.File) (string, error) {
	if in.messageSet && in.message == mailBodyFromStdin {
		return in.readStdin(stdin)
	}
	if in.messageSet || in.bodyWords {
		return in.message, nil
	}
	holds, err := mailStdinHoldsBytes(stdin)
	if err != nil {
		return "", fmt.Errorf(`%s: cannot tell whether standard input holds a body (%w); nothing sent. Give the body with -m "<body>" (-m "" for none), or read standard input with: %s`, in.verb, err, in.stdinForm)
	}
	if holds {
		return "", in.refuse("standard input holds text that gc does not read without -m -")
	}
	return in.message, nil
}

func (in mailBodyInput) readStdin(stdin *os.File) (string, error) {
	if stdin == nil {
		return "", in.refuse("-m - reads the body from standard input, but there is none")
	}
	if mailStdinIsTerminal(stdin) {
		return "", in.refuse("-m - reads the body from standard input, but standard input is a terminal")
	}
	data, err := readMailStdinBody(stdin, mailStdinBodyIdleWait, mailStdinBodyMaxBytes)
	switch {
	case errors.Is(err, errMailStdinIdle):
		return "", in.refuse(fmt.Sprintf("-m - waited %s on standard input, which stayed open and sent nothing more", mailStdinBodyIdleWait))
	case errors.Is(err, errMailStdinTooLarge):
		return "", fmt.Errorf("%s: -m - read more than %d bytes from standard input; nothing sent", in.verb, mailStdinBodyMaxBytes)
	case err != nil:
		return "", fmt.Errorf("%s: -m - could not read standard input: %w; nothing sent", in.verb, err)
	}
	body := strings.TrimRight(string(data), "\r\n")
	if strings.TrimSpace(body) == "" {
		return "", in.refuse("-m - read no body from standard input")
	}
	return body, nil
}

// refuse builds a one-line refusal that says nothing was sent and shows the
// here-document form that works.
func (in mailBodyInput) refuse(reason string) error {
	return fmt.Errorf("%s: %s; nothing sent. Use: %s", in.verb, reason, in.stdinForm)
}

// writeMailBodyRefusal reports a refusal from mailBodyInput.resolve as a JSON
// error under --json and as one stderr line otherwise.
func writeMailBodyRefusal(err error, jsonOut bool, stdout, stderr io.Writer) error {
	if jsonOut {
		writeJSONError(stdout, stderr, "invalid_arguments", err.Error(), 1)
		return errExit
	}
	fmt.Fprintln(stderr, err) //nolint:errcheck // best-effort stderr
	return errExit
}

// mailReplyBody returns a reply's body: the -m value, else the words after
// the message ID.
func mailReplyBody(args []string, message string) string {
	if message == "" && len(args) > 1 {
		return strings.Join(args[1:], " ")
	}
	return message
}

// mailStdinHoldsBytes reports whether stdin holds bytes a read would return
// now, without waiting for any. A terminal, /dev/null and an absent or closed
// standard input hold none; so do a pipe or socket with nothing buffered and a
// file read to its end.
func mailStdinHoldsBytes(stdin *os.File) (bool, error) {
	if stdin == nil {
		return false, nil
	}
	st, err := stdin.Stat()
	if errors.Is(err, os.ErrClosed) || errors.Is(err, syscall.EBADF) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	mode := st.Mode()
	switch {
	case mode.IsRegular():
		offset, err := stdin.Seek(0, io.SeekCurrent)
		if err != nil {
			return false, err
		}
		return st.Size() > offset, nil
	case mode&(os.ModeNamedPipe|os.ModeSocket) != 0:
		n, err := mailPipeBytesBuffered(stdin)
		return n > 0, err
	default:
		return false, nil
	}
}

// mailStdinIsTerminal reports whether stdin is an interactive terminal.
func mailStdinIsTerminal(stdin *os.File) bool {
	rc, err := stdin.SyscallConn()
	if err != nil {
		return false
	}
	isTerminal := false
	if err := rc.Control(func(fd uintptr) { isTerminal = term.IsTerminal(int(fd)) }); err != nil {
		return false
	}
	return isTerminal
}

// readMailStdinBody reads stdin to its end. Each wait for more input is
// bounded by idle, so an open pipe that never sends, or stops sending without
// closing, fails with errMailStdinIdle instead of hanging. A body over limit
// fails with errMailStdinTooLarge. On either failure a reader goroutine may
// stay blocked on stdin; the verb then fails and the process exits right
// after, as drainHookStdin accepts for the hook path.
func readMailStdinBody(stdin io.Reader, idle time.Duration, limit int) ([]byte, error) {
	type chunk struct {
		data []byte
		err  error
	}
	chunks := make(chan chunk)
	stop := make(chan struct{})
	defer close(stop)
	go func() {
		buf := make([]byte, 32<<10)
		for {
			n, err := stdin.Read(buf)
			select {
			case chunks <- chunk{data: bytes.Clone(buf[:n]), err: err}:
			case <-stop:
				return
			}
			if err != nil {
				return
			}
		}
	}()
	timer := time.NewTimer(idle)
	defer timer.Stop()
	var body []byte
	for {
		select {
		case c := <-chunks:
			body = append(body, c.data...)
			if len(body) > limit {
				return nil, errMailStdinTooLarge
			}
			if errors.Is(c.err, io.EOF) {
				return body, nil
			}
			if c.err != nil {
				return nil, c.err
			}
			timer.Reset(idle)
		case <-timer.C:
			return nil, errMailStdinIdle
		}
	}
}
