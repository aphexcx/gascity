package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/beads"
)

// Round-2 finding 5 on PR 210, at the opener: an external endpoint whose
// root/plaintext SQL probe is denied. A gateway open of it is admitted to be
// verified after the open (the open itself migrates nothing); any other open
// is refused before the linked library sees the store.
func TestAdmitNativeSchemaVerifiesAGatewayOpenAfterIt(t *testing.T) {
	denied := errors.New("Error 1045 (28000): Access denied for user 'root'")
	deniedRead := func(context.Context, string) (int, int, bool, error) { return 0, 0, false, denied }
	verify, err := admitNativeSchemaWith(context.Background(), deniedRead, func() bool { return true }, "/city")
	if err != nil || !verify {
		t.Fatalf("gateway open of an unreadable endpoint = (verify %v, %v), want admitted for verification after the open", verify, err)
	}
	verify, err = admitNativeSchemaWith(context.Background(), deniedRead, func() bool { return false }, "/city")
	if verify || !errors.Is(err, denied) {
		t.Fatalf("non-gateway open of an unreadable endpoint = (verify %v, %v), want refused with the probe's error", verify, err)
	}

	// Cursors gc can read decide before the open, gateway or not.
	libraryMain, libraryIgnored := beads.PinnedSchemaCursors()
	behind := func(context.Context, string) (int, int, bool, error) {
		return libraryMain, libraryIgnored - 5, true, nil
	}
	if verify, err := admitNativeSchemaWith(context.Background(), behind, func() bool { return true }, "/city"); verify || !beads.IsNativeSchemaMismatch(err) {
		t.Fatalf("readable store behind the library = (verify %v, %v), want refused before the open", verify, err)
	}
}

// The after-open half: the cursors read over the gateway connection decide,
// and an unreadable one refuses.
func TestVerifiedGatewaySchemaAdmitsOnlyTheLibrarysCursors(t *testing.T) {
	libraryMain, libraryIgnored := beads.PinnedSchemaCursors()
	if err := verifiedGatewaySchema("/city", libraryMain, libraryIgnored, nil); err != nil {
		t.Fatalf("at the library's cursors: %v", err)
	}
	if err := verifiedGatewaySchema("/city", libraryMain, libraryIgnored-5, nil); !beads.IsNativeSchemaMismatch(err) {
		t.Fatalf("behind the library: %v, want a NativeSchemaMismatchError", err)
	}
	readErr := errors.New("i/o timeout")
	if err := verifiedGatewaySchema("/city", 0, 0, readErr); !errors.Is(err, readErr) || !strings.Contains(err.Error(), "over its own gateway connection") {
		t.Fatalf("unreadable over the gateway: %v, want the read error named", err)
	}
}

// writeExternalCityScope writes a city whose own store is a direct external
// Dolt endpoint (server mode, not proxied).
func writeExternalCityScope(t *testing.T) string {
	t.Helper()
	return writeExternalCityScopeAt(t, "gateway.example.com", 3307)
}

// writeExternalCityScopeAt is writeExternalCityScope for an endpoint at host
// and port.
func writeExternalCityScopeAt(t *testing.T, host string, port int) string {
	t.Helper()
	t.Setenv("GC_BEADS", "bd")
	t.Setenv("GC_DOLT", "skip")
	cityPath := t.TempDir()
	if err := os.MkdirAll(filepath.Join(cityPath, ".beads"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cityPath, "city.toml"), []byte("[workspace]\nname = \"gateway\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cityPath, ".beads", "config.yaml"), []byte(fmt.Sprintf(`issue_prefix: demo
gc.endpoint_origin: city_canonical
gc.endpoint_status: verified
dolt.host: %s
dolt.port: %d
dolt.auto-start: false
`, host, port)), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cityPath, ".beads", "metadata.json"), []byte(`{"backend":"dolt","dolt_mode":"server","dolt_database":"demo","project_id":"demo-project"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	return cityPath
}

// deniedSQLEndpoint stands in for a gateway Dolt endpoint on loopback. It
// answers every MySQL sign-in with Error 1045, as a gateway answers a static
// (plaintext) sign-in, and records the user name each sign-in presented. A
// gateway sign-in presents the credential command's identity as that name.
type deniedSQLEndpoint struct {
	port  int
	mu    sync.Mutex
	users []string
}

func startDeniedSQLEndpoint(t *testing.T) *deniedSQLEndpoint {
	t.Helper()
	listener := listenOnRandomPort(t)
	endpoint := &deniedSQLEndpoint{port: listener.Addr().(*net.TCPAddr).Port}
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go endpoint.serve(conn)
		}
	}()
	t.Cleanup(func() {
		_ = listener.Close()
		<-done
	})
	return endpoint
}

// serve runs one MySQL handshake: a protocol 10 greeting, the client's
// handshake response (whose user name it records), and an access-denied
// error. A connection that closes before its response records nothing.
func (e *deniedSQLEndpoint) serve(conn net.Conn) {
	defer conn.Close() //nolint:errcheck // test endpoint
	if err := conn.SetDeadline(time.Now().Add(10 * time.Second)); err != nil {
		return
	}
	if err := writeMySQLPacket(conn, 0, mysqlGreeting()); err != nil {
		return
	}
	header := make([]byte, 4)
	if _, err := io.ReadFull(conn, header); err != nil {
		return
	}
	payload := make([]byte, int(header[0])|int(header[1])<<8|int(header[2])<<16)
	if _, err := io.ReadFull(conn, payload); err != nil {
		return
	}
	// Protocol 41 response: capabilities (4), max packet (4), charset (1),
	// filler (23), then the NUL-terminated user name.
	if len(payload) <= 32 {
		return
	}
	end := bytes.IndexByte(payload[32:], 0)
	if end < 0 {
		return
	}
	user := string(payload[32 : 32+end])
	e.mu.Lock()
	e.users = append(e.users, user)
	e.mu.Unlock()
	denied := append([]byte{0xff, 0x15, 0x04, '#'}, "28000Access denied for user"...)
	_ = writeMySQLPacket(conn, header[3]+1, denied)
}

func (e *deniedSQLEndpoint) reset() {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.users = nil
}

// signIns counts the sign-ins each user name made since the last reset.
func (e *deniedSQLEndpoint) signIns() map[string]int {
	e.mu.Lock()
	defer e.mu.Unlock()
	counts := map[string]int{}
	for _, user := range e.users {
		counts[user]++
	}
	return counts
}

func writeMySQLPacket(w io.Writer, seq byte, payload []byte) error {
	n := len(payload)
	_, err := w.Write(append([]byte{byte(n), byte(n >> 8), byte(n >> 16), seq}, payload...))
	return err
}

// mysqlGreeting is a protocol 10 handshake offering mysql_native_password
// without TLS.
func mysqlGreeting() []byte {
	const capabilities = 0x00000001 | 0x00000200 | 0x00008000 | 0x00080000 // long password, protocol 41, secure connection, plugin auth
	scramble := []byte("0123456789abcdefghij")
	greeting := append([]byte{10}, "8.0.0-denied\x00"...)
	greeting = append(greeting, 1, 0, 0, 0)
	greeting = append(greeting, scramble[:8]...)
	greeting = append(greeting, 0, capabilities&0xff, capabilities>>8&0xff, 0x21, 2, 0, capabilities>>16&0xff, capabilities>>24&0xff, 21)
	greeting = append(greeting, make([]byte, 10)...)
	greeting = append(greeting, scramble[8:]...)
	greeting = append(greeting, 0)
	return append(greeting, "mysql_native_password\x00"...)
}

// writeIdentityHelper writes a scratch credential command that appends one
// line to its marker file per run and prints a fake identity (never a real
// secret). It returns the command and the marker's path.
func writeIdentityHelper(t *testing.T, dir, identity string) (command, marker string) {
	t.Helper()
	marker = filepath.Join(dir, identity+".runs")
	command = filepath.Join(dir, identity+".sh")
	body := fmt.Sprintf("#!/bin/sh\nprintf 'ran\\n' >> %q\nprintf '%%s\\n' %q\n", marker, identity)
	if err := os.WriteFile(command, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	return command, marker
}

func helperRuns(t *testing.T, marker string) int {
	t.Helper()
	data, err := os.ReadFile(marker)
	if errors.Is(err, os.ErrNotExist) {
		return 0
	}
	if err != nil {
		t.Fatal(err)
	}
	return strings.Count(string(data), "ran\n")
}

// Round-2 finding 2 on PR 221: gateway admission approves the credential
// command the projected env selects (GC_DOLT_CRED_CMD here), so the linked
// library must sign in with that command on the open and on the reconnect's
// reopen alike — never with an ambient BEADS_DOLT_CREDENTIAL_COMMAND, and,
// with none set, never with the static user, whose open would run the
// library's schema init. The endpoint denies every sign-in, which also denies
// gc's own plaintext cursor probe, so each open reaches the library as a
// gateway open.
func TestNativeGatewayOpenSignsInWithTheAdmittedCredentialCommand(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	endpoint := startDeniedSQLEndpoint(t)
	city := writeExternalCityScopeAt(t, "127.0.0.1", endpoint.port)

	for _, tc := range []struct {
		name       string
		setAmbient bool
	}{
		{name: "ambient command set", setAmbient: true},
		{name: "no ambient command", setAmbient: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// The library caches a command's identity per command string for
			// the process, so each case gets helpers of its own.
			helpers := t.TempDir()
			admitted, admittedRuns := writeIdentityHelper(t, helpers, "admitted-identity")
			ambient, ambientRuns := writeIdentityHelper(t, helpers, "ambient-identity")
			t.Setenv("GC_DOLT_CRED_CMD", admitted)
			// An empty command is no command to the projection and the library.
			if tc.setAmbient {
				t.Setenv("BEADS_DOLT_CREDENTIAL_COMMAND", ambient)
			} else {
				t.Setenv("BEADS_DOLT_CREDENTIAL_COMMAND", "")
			}
			ctx := context.Background()
			env, err := nativeDoltOpenEnvForScope(city, nil, city)
			if err != nil {
				t.Fatalf("project the open env: %v", err)
			}
			freshEnv, err := nativeDoltOneShotOpenEnvForScopeContext(ctx, city, nil, city)
			if err != nil {
				t.Fatalf("project the reconnect env: %v", err)
			}
			for label, projected := range map[string]map[string]string{"open": env, "reconnect": freshEnv} {
				if got := projected["BEADS_DOLT_CREDENTIAL_COMMAND"]; got != admitted {
					t.Fatalf("%s env selects credential command %q, want the GC_DOLT_CRED_CMD helper", label, got)
				}
				if !nativeOpenIsGateway(city, city, projected) {
					t.Fatalf("%s is not admitted as a gateway open", label)
				}
			}

			// gc's own cursor probe signs in with the static user; measure how
			// many sign-ins one admission makes so the rest are the library's.
			endpoint.reset()
			if _, _, ok, err := preflightDatabaseSchemaCursorsContextReader(city)(ctx, city); ok || err == nil {
				t.Fatalf("cursor probe = (ok %v, %v), want the endpoint's denial", ok, err)
			}
			probeSignIns := endpoint.signIns()
			if len(probeSignIns) != 1 {
				t.Fatalf("cursor probe sign-ins = %v, want one static user", probeSignIns)
			}
			var staticUser string
			for user := range probeSignIns {
				staticUser = user
			}

			checkLibrarySignIns := func(phase string) {
				t.Helper()
				signIns := endpoint.signIns()
				if signIns["ambient-identity"] != 0 {
					t.Errorf("%s: the library signed in with the ambient identity: %v", phase, signIns)
				}
				if signIns["admitted-identity"] == 0 {
					t.Errorf("%s: the library never signed in with the admitted identity: %v", phase, signIns)
				}
				if got, want := signIns[staticUser], probeSignIns[staticUser]; got != want {
					t.Errorf("%s: static user %q signed in %d time(s), want %d (gc's cursor probe alone): the library made a static sign-in; all sign-ins %v", phase, staticUser, got, want, signIns)
				}
			}

			endpoint.reset()
			store, err := openNativeDoltStoreAtLibrarySchema(ctx, city, city, env)
			if err == nil {
				_ = store.CloseStore()
				t.Fatal("open of a denying endpoint succeeded")
			}
			checkLibrarySignIns("open")
			if helperRuns(t, admittedRuns) == 0 {
				t.Error("open: the admitted credential command never ran")
			}

			// The reconnect may reuse the identity the library cached for the
			// admitted command; the identity it signs in with is the proof.
			endpoint.reset()
			storage, err := openNativeStorageAtLibrarySchema(ctx, city, city, freshEnv)
			if err == nil {
				_ = storage.Close()
				t.Fatal("reconnect's reopen of a denying endpoint succeeded")
			}
			checkLibrarySignIns("reconnect")

			if runs := helperRuns(t, ambientRuns); runs != 0 {
				t.Errorf("the ambient credential command ran %d time(s); admission approved only the GC_DOLT_CRED_CMD helper", runs)
			}
		})
	}
}

// A native open authenticates as a gateway exactly when its env carries a
// credential command and the scope is an external, non-proxied endpoint.
func TestNativeOpenIsGatewayNeedsAnExternalEndpointAndACredentialCommand(t *testing.T) {
	city := writeExternalCityScope(t)
	target, ok, err := canonicalScopeDoltTarget(city, city)
	if err != nil || !ok || !target.External {
		t.Fatalf("fixture target = %+v ok=%v err=%v, want an external endpoint", target, ok, err)
	}
	if !nativeOpenIsGateway(city, city, map[string]string{"BEADS_DOLT_CREDENTIAL_COMMAND": "/opt/gc/bin/gc internal beads-credential"}) {
		t.Fatal("an external endpoint opened with a credential command was not read as a gateway open")
	}
	if nativeOpenIsGateway(city, city, map[string]string{"BEADS_DOLT_CREDENTIAL_COMMAND": "  "}) {
		t.Fatal("an open with no credential command was read as a gateway open")
	}
	managed := t.TempDir()
	if nativeOpenIsGateway(managed, managed, map[string]string{"BEADS_DOLT_CREDENTIAL_COMMAND": "/opt/gc/bin/gc internal beads-credential"}) {
		t.Fatal("a scope that is not an external endpoint was read as a gateway open")
	}
}
