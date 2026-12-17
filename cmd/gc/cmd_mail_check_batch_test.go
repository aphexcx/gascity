package main

import (
	"bytes"
	"strings"
	"testing"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/mail/beadmail"
	"github.com/gastownhall/gascity/internal/session"
)

func TestMailCheckTargetBatchesResolvedRecipients(t *testing.T) {
	store := &countingMailIdentityListStore{Store: beads.NewMemStore()}
	mp := beadmail.New(store)
	sess, err := store.Create(beads.Bead{
		Type:   session.BeadType,
		Labels: []string{session.LabelSession},
		Metadata: map[string]string{
			"alias":         "sky",
			"alias_history": "mayor",
		},
	})
	if err != nil {
		t.Fatalf("Create(session): %v", err)
	}
	if _, err := mp.Send("human", "sky", "current", "current alias body"); err != nil {
		t.Fatalf("Send(sky): %v", err)
	}
	if _, err := mp.Send("human", "mayor", "historical", "historical alias body"); err != nil {
		t.Fatalf("Send(mayor): %v", err)
	}
	if _, err := mp.Send("human", sess.ID, "by-id", "session id body"); err != nil {
		t.Fatalf("Send(id): %v", err)
	}
	if _, err := mp.Send("human", "other-worker", "other", "unrelated body"); err != nil {
		t.Fatalf("Send(other): %v", err)
	}

	target, err := resolveMailTargets(store, "sky")
	if err != nil {
		t.Fatalf("resolveMailTargets: %v", err)
	}
	if len(target.recipients) < 2 {
		t.Fatalf("target.recipients = %v, want multiple resolved routes", target.recipients)
	}

	var stdout, stderr bytes.Buffer
	code := doMailCheckTarget(mp, target, false, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("doMailCheckTarget = %d, want 0; stderr=%s", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "3 unread message(s) for sky") {
		t.Fatalf("stdout = %q, want 3 unread message(s) for sky", stdout.String())
	}
	if store.messageListCalls != 1 {
		t.Fatalf("message list calls = %d, want 1 for batched multi-route check", store.messageListCalls)
	}
}
