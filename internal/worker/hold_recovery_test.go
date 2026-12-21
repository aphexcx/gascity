package worker

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	sessionpkg "github.com/gastownhall/gascity/internal/session"
	"github.com/gastownhall/gascity/internal/sessionlog"
)

func TestHoldRecoveryCutoff(t *testing.T) {
	root := t.TempDir()
	start := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	info := sessionpkg.Info{
		ID: "test-worker", ProviderKind: "claude", SessionKey: "conversation",
		WorkDir: "/work/project", CreatedAt: start,
	}
	dir := filepath.Join(root, sessionlog.ProjectSlug(info.WorkDir))
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	paths := []string{root}
	const (
		answer  = `{"type":"assistant","timestamp":"2026-01-01T12:03:00Z","message":{"role":"assistant"}}`
		refusal = `{"type":"assistant","timestamp":"2026-01-01T12:05:00Z","isApiErrorMessage":true,"message":{"model":"<synthetic>"}}`
	)
	writeLines(t, filepath.Join(dir, "unrelated.jsonl"), answer)
	if _, err := HoldRecoveryCutoff(info, paths); err == nil {
		t.Fatal("used a different conversation when the keyed transcript was missing")
	}
	path := filepath.Join(dir, info.SessionKey+".jsonl")
	for _, tc := range []struct {
		name  string
		lines []string
		want  time.Time
	}{
		{"last answered turn", []string{answer, `{"type":"user","timestamp":"2026-01-01T12:04:00Z"}`, refusal}, start.Add(3 * time.Minute)},
		{"non-message record", []string{answer, `{"type":"system","message":"notice"}`, refusal}, start.Add(3 * time.Minute)},
		{"no answer", []string{refusal}, start},
		{"unreadable tail", []string{answer, `{"type":"assistant"`}, time.Time{}},
		{"missing answer time", []string{`{"type":"assistant"}`}, time.Time{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			writeLines(t, path, tc.lines...)
			got, err := HoldRecoveryCutoff(info, paths)
			if !got.Equal(tc.want) || (err != nil) != tc.want.IsZero() {
				t.Fatalf("cutoff = %v, err = %v, want %v (zero requires an error)", got, err, tc.want)
			}
		})
	}
	info.BuiltinAncestor = "builtin:claude"
	writeLines(t, path, answer, refusal)
	if got, err := HoldRecoveryCutoff(info, paths); err != nil || !got.Equal(start.Add(3*time.Minute)) {
		t.Fatalf("wrapped provider: got %v, %v, want real answer", got, err)
	}
	info.AwakeStartedAt = start.Add(4 * time.Minute).Format(time.RFC3339)
	writeLines(t, path, refusal)
	if got, err := HoldRecoveryCutoff(info, paths); err != nil || !got.Equal(start.Add(4*time.Minute)) {
		t.Fatalf("first refusal after restart: got %v, %v, want current start", got, err)
	}
}
