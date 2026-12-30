package runtime

import "time"

// TerminalObservation is what a runtime says of the terminal a session runs in.
type TerminalObservation struct {
	// Attached means that somebody has the session open, in one terminal or in several.
	Attached bool
	// CreatedAt is when the terminal was made. Nothing that runs in it is older.
	CreatedAt time.Time
}

// TerminalObserver is an optional extension for runtimes that can tell a session
// nobody has open from one they cannot read.
//
// [Provider.IsAttached] answers false in both cases, and for some runtimes also when
// more than one terminal is attached, so it is no ground to end a session on. Neither
// answer here depends on what the session's agent has written, unlike
// [Provider.GetLastActivity]. A non-nil err means that nothing is known.
type TerminalObserver interface {
	ObserveTerminal(name string) (TerminalObservation, error)
}

// ObserveTerminal asks sp, and returns [ErrInteractionUnsupported] for a runtime that
// has no such answer.
func ObserveTerminal(sp Provider, name string) (TerminalObservation, error) {
	if observer, ok := sp.(TerminalObserver); ok {
		return observer.ObserveTerminal(name)
	}
	return TerminalObservation{}, ErrInteractionUnsupported
}
