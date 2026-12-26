package events

func init() {
	RegisterPayload(MailAcked, NoPayload{})
	RegisterPayload(MailReturned, NoPayload{})
	RegisterPayload(BeadCommented, NoPayload{})
	RegisterPayload(DispatchOverdue, NoPayload{})
}
