package main

import (
	"github.com/gastownhall/gascity/internal/mail"
	"github.com/gastownhall/gascity/internal/mail/beadmail"
)

// ownMailbox reads a session's unread mail at exactly the addresses the session
// has, as its prompt hook does. The provider's own inbox looks each address up
// first. For a name the session has given up, that finds the session that has
// the name now, with all the mail that is stored under its ID.
type ownMailbox struct {
	provider  *beadmail.Provider
	addresses []string
}

// Inbox returns the session's unread mail, oldest first.
func (m ownMailbox) Inbox(string) ([]mail.Message, error) { return m.InboxRecipients(nil) }

// InboxRecipients is Inbox: the mailbox has its addresses already.
func (m ownMailbox) InboxRecipients([]string) ([]mail.Message, error) {
	open, err := m.provider.OpenRoutes(m.addresses)
	if err != nil {
		return nil, err
	}
	return open.Unread(), nil
}

// inboxReaderFor returns the reader of `gc mail inbox` for a target. With
// [dispatch] confirm on it lists a session's own mail alone, because a notice
// stored under its holder's ID is for that session and no other. `gc mail check`
// and `gc mail count` still look the addresses up.
func inboxReaderFor(mailbox commandMailbox, target resolvedMailTarget) mailInboxReader {
	provider, kept := mailbox.provider.(*beadmail.Provider)
	if !kept || len(target.sessionAddresses) == 0 || !mailConfirmEnabledForConfig(mailbox.cfg) {
		return mailbox.provider
	}
	return ownMailbox{provider: provider, addresses: target.sessionAddresses}
}
