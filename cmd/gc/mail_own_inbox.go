package main

import (
	"github.com/gastownhall/gascity/internal/mail"
	"github.com/gastownhall/gascity/internal/mail/beadmail"
)

// ownMailbox is a mail provider that lists and counts a session's mail at exactly
// the addresses the session has, as its prompt hook does. The provider's own reads
// look each address up first. For a name the session has given up, that finds the
// session that has the name now, with all the mail that is stored under its ID.
type ownMailbox struct {
	*beadmail.Provider
	addresses []string
}

// Inbox returns the session's unread mail, oldest first.
func (m ownMailbox) Inbox(string) ([]mail.Message, error) { return m.unread() }

// InboxRecipients is Inbox: the mailbox has its addresses already.
func (m ownMailbox) InboxRecipients([]string) ([]mail.Message, error) { return m.unread() }

// Check is Inbox, which marks nothing read either.
func (m ownMailbox) Check(string) ([]mail.Message, error) { return m.unread() }

// CheckRecipients is Check.
func (m ownMailbox) CheckRecipients([]string) ([]mail.Message, error) { return m.unread() }

func (m ownMailbox) unread() ([]mail.Message, error) {
	open, err := m.OpenRoutes(m.addresses)
	if err != nil {
		return nil, err
	}
	return open.Unread(), nil
}

// Count returns how much open mail the session has, and how much of it is unread.
func (m ownMailbox) Count(string) (total, unread int, err error) { return m.CountRecipients(nil) }

// CountRecipients is Count.
func (m ownMailbox) CountRecipients([]string) (total, unread int, err error) {
	open, err := m.OpenRoutes(m.addresses)
	if err != nil {
		return 0, 0, err
	}
	return open.Len(), len(open.Unread()), nil
}

// ownMailOf returns the provider that `gc mail inbox`, `check` and `count` read a
// target's mail from. With [dispatch] confirm on it gives a session its own mail
// alone, because a notice stored under its holder's ID is for that session and no
// other.
func ownMailOf(mailbox commandMailbox, target resolvedMailTarget) mail.Provider {
	provider, kept := mailbox.provider.(*beadmail.Provider)
	if !kept || len(target.sessionAddresses) == 0 || !mailConfirmEnabledForConfig(mailbox.cfg) {
		return mailbox.provider
	}
	return ownMailbox{Provider: provider, addresses: target.sessionAddresses}
}
