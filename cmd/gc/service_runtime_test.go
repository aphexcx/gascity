package main

import (
	"strings"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/mail"
	"github.com/gastownhall/gascity/internal/mail/beadmail"
	"github.com/gastownhall/gascity/internal/workspacesvc"
)

func serviceAlarmRuntime(alertTo string, provider mail.Provider) *serviceRuntime {
	return &serviceRuntime{cr: &CityRuntime{
		cfg: &config.City{Session: config.SessionConfig{ParkAlertTo: alertTo}},
		cs:  &controllerState{cityMailProv: provider},
	}}
}

func TestServiceAlarmIsMailedOnce(t *testing.T) {
	mailbox := beadmail.New(beads.NewMemStore())
	rt := serviceAlarmRuntime("operator", mailbox)
	alarm := workspacesvc.Alarm{
		ServiceName: "chat",
		Since:       time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC),
		Reason:      "socket directory /tmp/x is missing",
	}
	if err := rt.RaiseAlarm(alarm); err != nil {
		t.Fatal(err)
	}
	inbox, err := mailbox.Inbox("operator")
	if err != nil || len(inbox) != 1 {
		t.Fatalf("inbox = %+v, %v, want one mail", inbox, err)
	}
	if want := "Service chat has not been ready since 2026-01-02T03:04:05Z"; inbox[0].Subject != want {
		t.Errorf("subject = %q, want %q", inbox[0].Subject, want)
	}
	for _, want := range []string{alarm.Reason, "gc service doctor chat"} {
		if !strings.Contains(inbox[0].Body, want) {
			t.Errorf("body = %q, want it to say %q", inbox[0].Body, want)
		}
	}

	// A send whose answer was lost is tried again, even after its reader has
	// put the mail away.
	if err := mailbox.Archive(inbox[0].ID); err != nil {
		t.Fatal(err)
	}
	if err := rt.RaiseAlarm(alarm); err != nil {
		t.Fatal(err)
	}
	if inbox, err = mailbox.Inbox("operator"); err != nil || len(inbox) != 0 {
		t.Errorf("inbox after the second try = %+v, %v, want no new mail", inbox, err)
	}

	alarm.Since = alarm.Since.Add(time.Hour)
	if err := rt.RaiseAlarm(alarm); err != nil {
		t.Fatal(err)
	}
	if inbox, err = mailbox.Inbox("operator"); err != nil || len(inbox) != 1 {
		t.Errorf("inbox after the next outage = %+v, %v, want one mail", inbox, err)
	}
}

func TestServiceAlarmWithoutMail(t *testing.T) {
	alarm := workspacesvc.Alarm{ServiceName: "chat", Since: time.Now(), Reason: "no"}
	mailbox := mail.NewFake()
	if err := serviceAlarmRuntime(" ", mailbox).RaiseAlarm(alarm); err != nil {
		t.Errorf("no recipient: %v", err)
	}
	if got := mailbox.Messages(); len(got) != 0 {
		t.Errorf("no recipient: %+v", got)
	}
	if err := serviceAlarmRuntime("operator", nil).RaiseAlarm(alarm); err != nil {
		t.Errorf("no provider: %v", err)
	}
	if err := (&serviceRuntime{cr: &CityRuntime{}}).RaiseAlarm(alarm); err != nil {
		t.Errorf("no controller state: %v", err)
	}
	if err := serviceAlarmRuntime("operator", mail.NewFailFake()).RaiseAlarm(alarm); err == nil {
		t.Error("a failed send must be reported, so that it is tried again")
	}
}
