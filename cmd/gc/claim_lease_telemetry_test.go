package main

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/gastownhall/gascity/internal/beads"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	sdklog "go.opentelemetry.io/otel/sdk/log"
)

// bdCallLog keeps what the telemetry log is told of each call of bd.
type bdCallLog struct {
	mu    sync.Mutex
	verbs []string
	text  strings.Builder
}

func (l *bdCallLog) Export(_ context.Context, records []sdklog.Record) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, record := range records {
		record.WalkAttributes(func(kv attribute.KeyValue) bool {
			if kv.Key == "subcommand" {
				l.verbs = append(l.verbs, kv.Value.AsString())
			}
			l.text.WriteString(string(kv.Key) + "=" + kv.Value.String() + "\n")
			return true
		})
	}
	return nil
}

func (l *bdCallLog) Shutdown(context.Context) error   { return nil }
func (l *bdCallLog) ForceFlush(context.Context) error { return nil }

// leasesThroughBd keeps the city's rows in memory and its leases behind the bd program.
type leasesThroughBd struct {
	*beads.MemStore
	beads.ClaimLeaseRenewer
}

// What bd prints can leave this machine by the telemetry log, and its configuration can
// hold keys. So a round asks bd for the leases, moves the lease that runs low, and asks
// for nothing else.
func TestClaimLeaseRoundAsksBdForLeasesAlone(t *testing.T) {
	const secret = "a-marker-and-no-key"
	bin := t.TempDir()
	script := `#!/bin/sh
case " $* " in
*" config "*) echo '[{"key":"ado.pat","value":"` + secret + `"},{"key":"node_id","value":"mini"}]' ;;
*" list "*) echo '[{"id":"gc-1","status":"in_progress","assignee":"overseer","lease_expires_at":"2026-01-02T03:04:05Z","lease_granted_node":"mini",` +
		`"metadata":{"gc.session_id":"gc-s1","gc.claimed_at":"2026-01-02T03:00:00Z"}}]' ;;
*" sql "*) echo '{"rows_affected":1}' ;;
*) exit 1 ;;
esac
`
	if err := os.WriteFile(filepath.Join(bin, "bd"), []byte(script), 0o755); err != nil { //nolint:gosec // a stand-in program
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("GC_LOG_BD_OUTPUT", "true")

	calls := &bdCallLog{}
	provider, before := sdklog.NewLoggerProvider(sdklog.WithProcessor(sdklog.NewSimpleProcessor(calls))), otel.GetLoggerProvider()
	otel.SetLoggerProvider(provider)
	t.Cleanup(func() {
		otel.SetLoggerProvider(before)
		_ = provider.Shutdown(context.Background())
	})

	overseer := leaseSession("gc-s1", "city--overseer", map[string]string{"configured_named_identity": "overseer", "alias": "overseer"})
	w := newLeaseWorld(t, leaseConfig(), []beads.Bead{overseer, leaseTicket("gc-1", "overseer", "gc-s1")}, nil)
	w.cr.cityPath, _ = proxiedEnvTestCity(t)
	w.cr.standaloneCityStore = leasesThroughBd{w.city.MemStore, beads.NewBdStore(w.cr.cityPath, beads.ExecCommandRunner())}
	w.round()

	if strings.Contains(calls.text.String(), secret) {
		t.Errorf("the telemetry log was given bd's configuration:\n%s", calls.text.String())
	}
	if want := []string{"list", "sql"}; !slices.Equal(calls.verbs, want) {
		t.Errorf("bd was asked for %q, want %q; log:\n%s", calls.verbs, want, w.log.String())
	}
}
