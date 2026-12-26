package main

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestHookClaimArchiveSignal(t *testing.T) {
	city := t.TempDir()
	first := markHookClaim(city, io.Discard)
	second := markHookClaim(city, io.Discard)
	check := func(want int) {
		t.Helper()
		entries, err := os.ReadDir(filepath.Join(city, ".gc", "runtime", "hook-claims"))
		if err != nil || len(entries) != want {
			t.Fatalf("want %d live claims, got %v, %v", want, entries, err)
		}
		for _, entry := range entries {
			if !strings.HasPrefix(entry.Name(), fmt.Sprintf("%d.", os.Getpid())) {
				t.Fatalf("missing worker pid in %q", entry.Name())
			}
		}
	}
	check(2)
	first()
	check(1)
	second()
	check(0)
}
