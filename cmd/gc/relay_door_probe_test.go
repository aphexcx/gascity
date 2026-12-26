package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/gastownhall/gascity/internal/api"
	"github.com/gastownhall/gascity/internal/clientcontext"
	"github.com/gastownhall/gascity/internal/events"
	"github.com/gastownhall/gascity/internal/mail"
)

// These probes pin what gc sends to a mail-only door that stands in for
// another city, and what it needs back, so a gc change that breaks the mail
// relay's local door fails here. gc's remote client is built from the context
// the way gc builds it, and only its transport is swapped for the stand-in
// door, served in process.

// relayProbeNoDial is the address every probe context names. The stand-in
// door answers in process, so nothing ever dials it.
const relayProbeNoDial = "http://127.0.0.1:1"

func relayProbeCity(t *testing.T, extra string) *charHarness {
	t.Helper()
	clearRemoteMailIdentityEnv(t)
	t.Setenv("GC_NO_API", "")
	t.Setenv("GC_MAIL", "")
	city := newCharCity(t, "[workspace]\nname = 'alpha'\nprefix = 'al'\n"+extra, nil)
	t.Setenv("GC_CITY", city.cityPath)
	t.Setenv("GC_ALIAS", "sender")
	return city
}

func relayProbeContext(t *testing.T, name, url, credential string) {
	t.Helper()
	var stderr bytes.Buffer
	ctx := clientcontext.Context{Name: name, City: "beta", URL: url, CredentialCommand: credential}
	if rc := doContextAdd(ctx, io.Discard, &stderr); rc != 0 {
		t.Fatal(stderr.String())
	}
}

// relayProbeDoor is a stand-in door served in process: each request goes to
// the handler through a recorder, with no socket.
type relayProbeDoor http.HandlerFunc

func (d relayProbeDoor) RoundTrip(r *http.Request) (*http.Response, error) {
	rec := httptest.NewRecorder()
	d(rec, r)
	if r.Body != nil {
		_ = r.Body.Close()
	}
	resp := rec.Result()
	resp.Request = r
	return resp, nil
}

// relayProbeTarget resolves the context "peer" the way gc's --context flag
// does and builds gc's remote client for it, with the context's credential
// command and the stand-in door as its transport.
func relayProbeTarget(t *testing.T, door http.HandlerFunc) (*api.Client, *remoteTarget) {
	t.Helper()
	file, err := clientcontext.Load(DefaultPath())
	if err != nil {
		t.Fatal(err)
	}
	target, err := targetFromContext(file, "peer", remoteSourceContextFlag)
	if err != nil {
		t.Fatal(err)
	}
	return relayProbeClient(t, target, door), target
}

func relayProbeClient(t *testing.T, target *remoteTarget, door http.HandlerFunc) *api.Client {
	t.Helper()
	opts, err := remoteClientOptions(target)
	if err != nil {
		t.Fatal(err)
	}
	opts.RESTTransport = relayProbeDoor(door)
	c, err := api.NewRemoteCityScopedClient(target.BaseURL, target.CityName, opts)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// relayProbeSend runs gc mail send's remote arm: gc mail send TO [BODY...]
// with -s subject and -m message.
func relayProbeSend(c *api.Client, target *remoteTarget, args []string, notify bool, subject, message string) (int, string, string) {
	var stdout, stderr bytes.Buffer
	code := cmdMailSendRemote(c, target, args, notify, false, "", "", subject, message, false, &stdout, &stderr)
	return code, stdout.String(), stderr.String()
}

func relayProbeCreated(w http.ResponseWriter, body string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	_, _ = io.WriteString(w, body)
}

func TestRelayDoorProbeSend(t *testing.T) {
	for _, tc := range []struct{ name, prefix string }{
		{"loopback", ""}, {"service_mount", "/v0/city/alpha/svc/door"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			relayProbeCity(t, "")
			relayProbeContext(t, "peer", relayProbeNoDial+tc.prefix, "")
			var calls atomic.Int32
			c, target := relayProbeTarget(t, func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				if r.Method != http.MethodPost || r.URL.RequestURI() != tc.prefix+"/v0/city/beta/mail" {
					t.Errorf("unexpected request %s %s", r.Method, r.URL.RequestURI())
				}
				if r.Header.Get("Content-Type") != "application/json" || r.Header.Get("X-GC-Request") != "true" {
					t.Error("missing JSON content type or CSRF marker")
				}
				for _, key := range []string{"Authorization", "X-GC-City-Write", "Idempotency-Key"} {
					if r.Header.Get(key) != "" {
						t.Errorf("unexpected %s", key)
					}
				}
				var body map[string]string
				want := map[string]string{"from": "alpha/sender", "to": "reader", "subject": "Question", "body": "Any news?"}
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil || !reflect.DeepEqual(body, want) {
					t.Errorf("body=%v, error=%v", body, err)
				}
				relayProbeCreated(w, `{"id":"mail-1","from":"alpha/sender","to":"reader"}`)
			})
			code, out, _ := relayProbeSend(c, target, []string{"reader"}, false, "Question", "Any news?")
			if code != 0 || calls.Load() != 1 || out != "Sent message mail-1 to reader (as alpha/sender)\n" {
				t.Fatalf("exit=%d requests=%d stdout=%q", code, calls.Load(), out)
			}
		})
	}
}

// gc runs the context's credential command itself, through sh, once per
// client; the helper records each run and prints a credential.
func TestRelayDoorProbeBearer(t *testing.T) {
	relayProbeCity(t, "")
	dir := t.TempDir()
	helper := filepath.Join(dir, "credential")
	mints := filepath.Join(dir, "calls")
	script := "#!/bin/sh\nprintf 'mint\\n' >> \"$1\"\nprintf '%s\\n' '{\"token\":\"probe-only\",\"expiration_timestamp\":\"2099-01-01T00:00:00Z\"}'\n"
	if err := os.WriteFile(helper, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	relayProbeContext(t, "peer", relayProbeNoDial, strconv.Quote(helper)+" "+strconv.Quote(mints))
	var calls atomic.Int32
	c, target := relayProbeTarget(t, func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		if r.Method != http.MethodPost || r.Header.Get("Authorization") != "Bearer probe-only" {
			t.Error("expected a POST carrying the helper's bearer")
		}
		if n == 1 {
			w.Header().Set("Content-Type", "application/problem+json")
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = io.WriteString(w, `{"title":"Unauthorized","status":401,"detail":"credential expired"}`)
			return
		}
		relayProbeCreated(w, `{"id":"unexpected-retry"}`)
	})
	code, out, diagnostic := relayProbeSend(c, target, []string{"reader", "Question"}, false, "", "")
	b, err := os.ReadFile(mints)
	if code != 1 || err != nil || string(b) != "mint\n" || calls.Load() != 1 || out != "" || !strings.Contains(diagnostic, "credential expired") {
		t.Errorf("exit=%d mints=%q read error=%v requests=%d stdout=%q diagnostic=%q", code, b, err, calls.Load(), out, diagnostic)
	}
}

func TestRelayDoorProbeSendResponse(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		body   string
		exit   int
	}{
		{"ok_instead_of_created", http.StatusOK, `{"id":"mail-1"}`, 1},
		{"created_without_body", http.StatusCreated, "", 1},
		{"created_empty_object", http.StatusCreated, "{}", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			relayProbeCity(t, "")
			relayProbeContext(t, "peer", relayProbeNoDial, "")
			c, target := relayProbeTarget(t, func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.body)
			})
			code, out, _ := relayProbeSend(c, target, []string{"reader", "Question"}, false, "", "")
			if code != tc.exit || tc.exit == 0 && out != "Sent message  to  (as )\n" || tc.exit != 0 && out != "" {
				t.Errorf("exit=%d confirmation=%q", code, out)
			}
		})
	}
}

// relayProbeNotifyRefusal is the answer a city gives that does not take the
// notify field: one validation error naming body.notify.
const relayProbeNotifyRefusal = `{"title":"Unprocessable Entity","status":422,"detail":"validation failed","errors":[{"message":"unexpected property","location":"body.notify"}]}`

// gc mail send --notify asks the other city for a turn with a notify field,
// and sends once more without it when the city answers that it does not take
// the field. gc mail reply --notify to another city is refused before
// anything is sent.
func TestRelayDoorProbeNotify(t *testing.T) {
	relayProbeCity(t, "")
	relayProbeContext(t, "peer", relayProbeNoDial, "")
	var bodies []map[string]any
	c, target := relayProbeTarget(t, func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("body: %v", err)
		}
		bodies = append(bodies, body)
		if _, asked := body["notify"]; asked {
			w.Header().Set("Content-Type", "application/problem+json")
			w.WriteHeader(http.StatusUnprocessableEntity)
			_, _ = io.WriteString(w, relayProbeNotifyRefusal)
			return
		}
		relayProbeCreated(w, `{"id":"mail-1","from":"alpha/sender","to":"reader"}`)
	})
	code, out, diagnostic := relayProbeSend(c, target, []string{"reader", "Answer"}, true, "", "")
	if code != 0 || len(bodies) != 2 || bodies[0]["notify"] != true || bodies[1]["notify"] != nil {
		t.Fatalf("exit=%d bodies=%v diagnostic=%q", code, bodies, diagnostic)
	}
	if !strings.Contains(diagnostic, "retrying without --notify") || out != "Sent message mail-1 to reader (as alpha/sender); peer did not accept the turn request\n" {
		t.Errorf("stdout=%q diagnostic=%q", out, diagnostic)
	}

	var stdout, stderr bytes.Buffer
	if code := cmdMailReplyRemote(c, target, []string{"recipient-or-id", "Answer"}, "", "", true, false, &stdout, &stderr); code != 1 || !strings.Contains(stderr.String(), "reply without --notify") {
		t.Errorf("reply --notify: exit=%d stderr=%q", code, &stderr)
	}
	if len(bodies) != 2 {
		t.Errorf("reply --notify sent %d requests", len(bodies)-2)
	}
}

// gc mail reply to a mail from another city resolves the context for the
// sender's city as gc mail reply does, and sends a new mail through it.
func TestRelayDoorProbeReply(t *testing.T) {
	for _, tc := range []struct {
		name               string
		contexts           []string
		config, diagnostic string
	}{
		{name: "one", contexts: []string{"peer"}},
		{name: "none", diagnostic: `no context for city "beta"`},
		{name: "two", contexts: []string{"peer", "direct"}, diagnostic: `multiple contexts for city "beta"`},
		{name: "local_rig", contexts: []string{"peer"}, config: "\n[[rigs]]\nname='beta'\npath='beta'\n", diagnostic: "matches both a local address namespace"},
		{name: "bare_agent", contexts: []string{"peer"}, config: "\n[[agent]]\nname='beta'\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			city := relayProbeCity(t, tc.config)
			provider := city.cs.MailProvider("")
			original, err := provider.Send("beta/someone", "human", "Question", "Any news?")
			if err != nil {
				t.Fatal(err)
			}
			for _, name := range tc.contexts {
				relayProbeContext(t, name, relayProbeNoDial, "")
			}
			var calls atomic.Int32
			door := func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				if r.Method != http.MethodPost || r.URL.RequestURI() != "/v0/city/beta/mail" {
					t.Errorf("reply request=%s %s", r.Method, r.URL.RequestURI())
				}
				var body map[string]string
				want := map[string]string{"from": "alpha/sender", "to": "someone", "subject": "Re: Question", "body": "Answer"}
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil || !reflect.DeepEqual(body, want) {
					t.Errorf("reply body=%v, error=%v", body, err)
				}
				relayProbeCreated(w, `{"id":"reply-1","to":"someone","from":"alpha/sender"}`)
			}
			// What gc mail reply does after it reads the original: resolve the
			// sender's city to one context, then send through it.
			cfg := city.cs.Config()
			resolver := mailReplyResolver{cfg: cfg, sessions: city.cs.SessionsBeadStore().Store}
			target, recipient, err := resolver.target(original, false, io.Discard)
			if tc.diagnostic != "" {
				if err == nil || !strings.Contains(err.Error(), tc.diagnostic) || calls.Load() != 0 {
					t.Errorf("requests=%d refusal=%v", calls.Load(), err)
				}
			} else {
				if err != nil || target == nil {
					t.Fatalf("target=%v refusal=%v", target, err)
				}
				c := relayProbeClient(t, target, door)
				from := loadedCityName(cfg, city.cityPath) + "/" + remoteMailIdentity(city.cityPath, cfg)
				subject := mail.ReplySubject("", original.Subject, "Answer")
				var stdout, stderr bytes.Buffer
				if code := sendRemoteReply(c, target, events.Discard, original.ID, recipient, from, subject, "Answer", true, false, &stdout, &stderr); code != 1 || !strings.Contains(stderr.String(), "reply without --notify") || calls.Load() != 0 {
					t.Fatalf("notify: exit=%d requests=%d diagnostic=%q", code, calls.Load(), &stderr)
				}
				if code := sendRemoteReply(c, target, events.Discard, original.ID, recipient, from, subject, "Answer", false, false, &stdout, &stderr); code != 0 || calls.Load() != 1 {
					t.Errorf("exit=%d, %d reply requests; stderr=%q", code, calls.Load(), &stderr)
				}
			}
			inbox, err := provider.Inbox("beta/someone")
			if err != nil || len(inbox) != 0 {
				t.Errorf("local reply deliveries=%d error=%v", len(inbox), err)
			}
		})
	}
}

func TestRelayDoorProbeMailOnly(t *testing.T) {
	relayProbeCity(t, "")
	relayProbeContext(t, "peer", relayProbeNoDial, "")
	c, target := relayProbeTarget(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && r.URL.Path == "/v0/city/beta/mail" {
			relayProbeCreated(w, `{"id":"mail-1","to":"reader","from":"alpha/sender"}`)
			return
		}
		w.Header().Set("Content-Type", "application/problem+json")
		w.WriteHeader(http.StatusNotFound)
		_, _ = io.WriteString(w, `{"title":"Not Found","status":404,"detail":"mail-only door"}`)
	})
	if code, out, diagnostic := relayProbeSend(c, target, []string{"reader", "Question"}, false, "", ""); code != 0 {
		t.Fatalf("send: exit=%d stdout=%q stderr=%q", code, out, diagnostic)
	}
	for _, read := range []struct {
		command string
		run     func(stdout, stderr io.Writer) int
	}{
		{"session list", func(stdout, stderr io.Writer) int {
			return routeSessionList("", "", "", c, "", false, stdout, stderr)
		}},
		{"mail inbox", func(stdout, stderr io.Writer) int {
			return cmdMailInboxRemote(c, target, []string{"reader"}, false, stdout, stderr)
		}},
	} {
		var stdout, stderr bytes.Buffer
		code := read.run(&stdout, &stderr)
		want := "gc " + read.command + ": API error: mail-only door"
		if code != 1 || stdout.Len() != 0 || !strings.Contains(stderr.String(), want) {
			t.Errorf("%s: exit=%d stdout=%q stderr=%q", read.command, code, &stdout, &stderr)
		}
		t.Logf("%s: %s", read.command, strings.TrimSpace(stderr.String()))
	}
}
