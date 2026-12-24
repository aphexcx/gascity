package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/clientauth"
	"github.com/gastownhall/gascity/internal/mailrelay/agent"
	"github.com/spf13/cobra"
)

func agentRoot(env map[string]string) (*cobra.Command, *bytes.Buffer) {
	root := &cobra.Command{Use: "gc-mail-relay", SilenceErrors: true, SilenceUsage: true}
	root.AddCommand(newAgentCommands(func(k string) string { return env[k] })...)
	var out bytes.Buffer
	root.SetOut(&out)
	root.SetErr(&out)
	return root, &out
}

// cityFiles writes a signing key with the given mode and a peers folder.
func cityFiles(t *testing.T, mode os.FileMode) (dir, key string) {
	t.Helper()
	dir = t.TempDir()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	key = filepath.Join(dir, "signing.key")
	if err := os.WriteFile(key, []byte(base64.StdEncoding.EncodeToString(priv.Seed())+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(key, mode); err != nil {
		t.Fatal(err)
	}
	peer, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(dir, "peers"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "peers", "hub.pub"), []byte(base64.StdEncoding.EncodeToString(peer)+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return dir, key
}

func settingArgs(dir, key string) []string {
	return []string{
		"--city=alpha", "--signing-key=" + key, "--encryption-keys-dir=" + filepath.Join(dir, "keys"),
		"--peers-dir=" + filepath.Join(dir, "peers"), "--state-dir=" + filepath.Join(dir, "state"),
		"--relay-url=https://relay.invalid", "--api-url=http://127.0.0.1:1", "--gc-city=alpha",
	}
}

// A3 at the command line: each verb exits non-zero with one plain line and
// does nothing when the signing key is open to group or others.
func TestAgentVerbsRefuseOpenSigningKey(t *testing.T) {
	for _, args := range [][]string{{"keygen"}, {"send", "hub/writer", "-s", "subject"}, {"run"}} {
		t.Run(args[0], func(t *testing.T) {
			dir, key := cityFiles(t, 0o644)
			before := digest(t, key)
			root, out := agentRoot(nil)
			root.SetArgs(append(args, settingArgs(dir, key)...))
			err := root.Execute()
			if err == nil || !strings.Contains(err.Error(), "signing key") || strings.Contains(err.Error(), "\n") {
				t.Fatalf("%s: %v", args[0], err)
			}
			if out.Len() != 0 {
				t.Fatalf("%s printed %q", args[0], out.String())
			}
			for _, made := range []string{"keys", "state"} {
				if _, err := os.Stat(filepath.Join(dir, made)); !os.IsNotExist(err) {
					t.Fatalf("%s made %s: %v", args[0], made, err)
				}
			}
			if digest(t, key) != before {
				t.Fatal("the signing key file changed")
			}
		})
	}
}

func TestSendVerbNotifyIsOptIn(t *testing.T) {
	cmd := newSendCommand(func(string) string { return "" })
	if notify, err := cmd.Flags().GetBool("notify"); err != nil || notify {
		t.Fatalf("default notify = %v, %v, want false", notify, err)
	}
	if err := cmd.ParseFlags([]string{"--notify", "hub/reader"}); err != nil {
		t.Fatal(err)
	}
	if notify, err := cmd.Flags().GetBool("notify"); err != nil || !notify {
		t.Fatalf("--notify = %v, %v, want true", notify, err)
	}
}

// The send verb exits non-zero for a subject the city's store could never
// take, naming the rule it broke, and makes nothing. The relay address is a
// closed loopback port, so nothing could leave the machine.
func TestSendVerbRefusesUnfileableSubject(t *testing.T) {
	for _, tc := range []struct{ name, subject, rule string }{
		{"blank", " ", "blank"},
		{"starts with a dash", "-1 from me", "dash"},
		{"over 500 bytes", strings.Repeat("s", 501), "500 bytes"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir, key := cityFiles(t, 0o600)
			root, out := agentRoot(nil)
			args := append([]string{"send", "hub/writer", "--subject=" + tc.subject}, settingArgs(dir, key)...)
			root.SetArgs(append(args, "--relay-url=http://127.0.0.1:1"))
			err := root.Execute()
			if err == nil || !strings.Contains(err.Error(), tc.rule) || strings.Contains(err.Error(), "\n") {
				t.Fatalf("send: %v, want one line naming %q", err, tc.rule)
			}
			if out.Len() != 0 {
				t.Fatalf("send printed %q", out.String())
			}
			if _, err := os.Stat(filepath.Join(dir, "state")); !os.IsNotExist(err) {
				t.Fatalf("send made its state folder: %v", err)
			}
		})
	}
}

// The send verb carries each --file; one that cannot go refuses the mail in
// one line and makes nothing.
func TestSendVerbRefusesAFolderAsAFile(t *testing.T) {
	dir, key := cityFiles(t, 0o600)
	root, out := agentRoot(nil)
	args := append([]string{"send", "hub/writer", "--subject=files", "--file=" + filepath.Join(dir, "peers")}, settingArgs(dir, key)...)
	root.SetArgs(append(args, "--relay-url=http://127.0.0.1:1"))
	err := root.Execute()
	if err == nil || !strings.Contains(err.Error(), "is not a regular file") || strings.Contains(err.Error(), "\n") {
		t.Fatalf("send: %v, want one line refusing the folder", err)
	}
	if out.Len() != 0 {
		t.Fatalf("send printed %q", out.String())
	}
	if _, err := os.Stat(filepath.Join(dir, "state")); !os.IsNotExist(err) {
		t.Fatalf("send made its state folder: %v", err)
	}
}

// The send verb hands over everything its arguments name: --notify and every
// --file, together and each without the other.
func TestSendVerbHandsOverNotifyAndFiles(t *testing.T) {
	for _, tc := range []struct {
		name   string
		args   []string
		notify bool
		files  []string
	}{
		{"both", []string{"--notify", "--file=notes.txt", "--file=a,b.bin"}, true, []string{"notes.txt", "a,b.bin"}},
		{"files alone", []string{"--file=notes.txt"}, false, []string{"notes.txt"}},
		{"notify alone", []string{"--notify"}, true, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var sent []agent.Outgoing
			cmd := sendCommand(func(string) string { return "" }, func(_ context.Context, _ agent.Settings, _ agent.Deps, m agent.Outgoing) (string, error) {
				sent = append(sent, m)
				return "MAILID", nil
			})
			var out bytes.Buffer
			cmd.SetOut(&out)
			cmd.SetErr(&out)
			dir, key := cityFiles(t, 0o600)
			args := append([]string{"hub/writer", "--from=reader", "--subject=both", "--message=text"}, tc.args...)
			cmd.SetArgs(append(args, settingArgs(dir, key)...))
			if err := cmd.Execute(); err != nil {
				t.Fatal(err)
			}
			want := []agent.Outgoing{{To: "hub/writer", From: "reader", Subject: "both", Body: "text", Notify: tc.notify, Files: tc.files}}
			if !reflect.DeepEqual(sent, want) {
				t.Fatalf("send was handed %+v, want %+v", sent, want)
			}
			if out.String() != "MAILID\n" {
				t.Fatalf("send printed %q", out.String())
			}
		})
	}
}

// Settings reach keygen from a settings file named in the environment.
func TestKeygenCommandReadsSettingsFile(t *testing.T) {
	dir, key := cityFiles(t, 0o600)
	file := filepath.Join(dir, "agent.toml")
	content := "city = \"alpha\"\nsigning-key = \"" + key + "\"\nencryption-keys-dir = \"" + filepath.Join(dir, "keys") + "\"\n"
	if err := os.WriteFile(file, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	root, out := agentRoot(map[string]string{"GC_MAIL_RELAY_CONFIG": file})
	root.SetArgs([]string{"keygen"})
	if err := root.Execute(); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "public-key ") || !strings.Contains(out.String(), "key-id ") {
		t.Fatalf("keygen printed %q", out.String())
	}
	matches, err := filepath.Glob(filepath.Join(dir, "keys", "*.key"))
	if err != nil || len(matches) != 1 {
		t.Fatalf("key files %v, %v", matches, err)
	}
}

func TestDefaultSender(t *testing.T) {
	if got := defaultSender(func(string) string { return "" }); got != "human" {
		t.Fatalf("no identity: %q", got)
	}
	env := map[string]string{"GC_SESSION_ID": "s-1", "GC_AGENT": "rig/worker"}
	if got := defaultSender(func(k string) string { return env[k] }); got != "rig/worker" {
		t.Fatalf("agent before session id: %q", got)
	}
}

func digest(t *testing.T, path string) [32]byte {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return sha256.Sum256(b)
}

// tokenState writes a state folder holding a door token with the given mode.
func tokenState(t *testing.T, token string, mode os.FileMode) string {
	t.Helper()
	state := filepath.Join(t.TempDir(), "state")
	if err := os.Mkdir(state, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(state, "door-token"), []byte(token+"\n"), mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Join(state, "door-token"), mode); err != nil {
		t.Fatal(err)
	}
	return state
}

// A2 at the command line: door-token prints one line, the JSON gc reads
// from a context's credential command, with the token and an expiry in the
// future.
func TestDoorTokenVerbPrintsGCsCredential(t *testing.T) {
	token := strings.Repeat("5a", 32)
	state := tokenState(t, token, 0o600)
	root, out := agentRoot(nil)
	root.SetArgs([]string{"door-token", "--state-dir=" + state})
	if err := root.Execute(); err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(out.String(), "\n"); n != 1 || !strings.HasSuffix(out.String(), "\n") {
		t.Fatalf("door-token printed %d lines", n)
	}
	var result clientauth.ExecResult
	dec := json.NewDecoder(out)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&result); err != nil {
		t.Fatal(err)
	}
	expires, err := time.Parse(time.RFC3339, result.ExpirationTimestamp)
	if result.Token != token || err != nil || !expires.After(time.Now()) {
		t.Fatalf("door-token's credential expires %q (%v), token matches: %t", result.ExpirationTimestamp, err, result.Token == token)
	}
}

// door-token only reads the token: with none, or with one the group or
// others can read, it exits non-zero and prints nothing.
func TestDoorTokenVerbRefuses(t *testing.T) {
	for _, tc := range []struct {
		name, state, want string
	}{
		{"no token yet", t.TempDir(), "run makes it"},
		{"token open to others", tokenState(t, strings.Repeat("5a", 32), 0o644), "open to group or others"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root, out := agentRoot(nil)
			root.SetArgs([]string{"door-token", "--state-dir=" + tc.state})
			err := root.Execute()
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("door-token: %v", err)
			}
			if out.Len() != 0 {
				t.Fatalf("door-token printed %d bytes", out.Len())
			}
		})
	}
}

// A6 at the command line: run with a door off loopback exits non-zero with
// one line naming the setting, before it makes anything.
func TestRunRefusesADoorOffLoopback(t *testing.T) {
	for _, door := range []string{"0.0.0.0:8471", "192.0.2.1:8471", ":8471"} {
		t.Run(door, func(t *testing.T) {
			dir, key := cityFiles(t, 0o600)
			root, out := agentRoot(map[string]string{"GC_MAIL_RELAY_DOOR": door})
			root.SetArgs(append([]string{"run"}, settingArgs(dir, key)...))
			err := root.Execute()
			if err == nil || !strings.Contains(err.Error(), "setting door") || strings.Contains(err.Error(), "\n") {
				t.Fatalf("run: %v", err)
			}
			if out.Len() != 0 {
				t.Fatalf("run printed %q", out.String())
			}
			for _, made := range []string{"keys", "state"} {
				if _, err := os.Stat(filepath.Join(dir, made)); !os.IsNotExist(err) {
					t.Fatalf("run made %s: %v", made, err)
				}
			}
		})
	}
}
