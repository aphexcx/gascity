package events

import (
	"slices"
	"testing"
)

func TestDispatchEventTypesRegistered(t *testing.T) {
	wantTypes := []string{
		"mail.acked",
		"mail.returned",
		"bead.commented",
		"dispatch.overdue",
	}
	for _, evt := range wantTypes {
		if !slices.Contains(KnownEventTypes, evt) {
			t.Errorf("%q is missing from KnownEventTypes", evt)
		}
		if _, ok := LookupPayload(evt); !ok {
			t.Errorf("%q has no registered payload via LookupPayload", evt)
		}
	}
}
