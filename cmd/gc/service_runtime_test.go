package main

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/mail"
	"github.com/gastownhall/gascity/internal/mail/beadmail"
	"github.com/gastownhall/gascity/internal/testutil"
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

func TestServiceDoctorNamesAMissingSocketDirectory(t *testing.T) {
	tmp := testutil.ShortTempDir(t, "gcsd-")
	t.Setenv("TMPDIR", tmp)
	cfg := &config.City{Services: []config.Service{{
		Name: "chat",
		Kind: "proxy_process",
		Process: config.ServiceProcessConfig{Command: []string{
			"sh", "-c", `dir=$(dirname "$GC_SERVICE_SOCKET"); mv "$dir" "$dir.moved"; exit 1`,
		}},
	}}}
	mgr := workspacesvc.NewManager(&serviceRuntime{cr: &CityRuntime{cityPath: t.TempDir(), cityName: "test-city", cfg: cfg}})
	t.Cleanup(func() { _ = mgr.Close() })
	if err := mgr.Reload(); err != nil {
		t.Fatal(err)
	}
	status, _ := mgr.Get("chat")

	var stdout, stderr bytes.Buffer
	if code := doServiceDoctor("", cfg, fakeServiceReader{get: map[string]workspacesvc.Status{"chat": status}}, "chat", false, &stdout, &stderr); code != 0 {
		t.Fatalf("code = %d, stderr: %s", code, stderr.String())
	}
	if out := stdout.String(); !strings.Contains(out, "Reason:            socket directory "+tmp) || !strings.Contains(out, " is missing: ") {
		t.Errorf("the doctor does not say that the socket directory is missing:\n%s", out)
	}
}

// The services' log lines go where the city's own go. In a supervisor that runs
// in the foreground only those reach supervisor.log.
func TestServiceLogGoesToTheCitysOutput(t *testing.T) {
	var out bytes.Buffer
	cfg := &config.City{Services: []config.Service{{Name: "chat", Kind: "proxy_process", Process: config.ServiceProcessConfig{Command: []string{"/missing/program"}}}}}
	t.Setenv("TMPDIR", testutil.ShortTempDir(t, "gcsl-"))
	mgr := workspacesvc.NewManager(&serviceRuntime{cr: &CityRuntime{cityPath: t.TempDir(), cityName: "test-city", cfg: cfg, stderr: &out}})
	t.Cleanup(func() { _ = mgr.Close() })
	if err := mgr.Reload(); err != nil {
		t.Fatal(err)
	}
	now := time.Now().Add(time.Minute)
	mgr.Tick(t.Context(), now)
	mgr.Tick(t.Context(), now.Add(time.Hour))
	if !strings.Contains(out.String(), "ALARM: service chat") {
		t.Errorf("the city's output = %q, want the alarm in it", out.String())
	}
}
