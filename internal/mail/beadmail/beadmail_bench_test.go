package beadmail

import (
	"fmt"
	"testing"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/mail"
)

// BenchmarkArchivedDedupProbe measures the store lookup for a new alert
// and a retry after archive, excluding the cost of sending a new message.
func BenchmarkArchivedDedupProbe(b *testing.B) {
	for _, n := range []int{100, 10000} {
		archive := make([]beads.Bead, n)
		for i := range archive {
			id := fmt.Sprintf("message-%d", i)
			archive[i] = beads.Bead{
				ID: id, Type: messageBeadType, Status: "closed", Assignee: "operator",
				Metadata: map[string]string{mail.DedupKeyMetadataKey: id},
			}
		}
		p := New(beads.NewMemStoreFrom(n, archive, nil))
		for _, tc := range []struct {
			name, key string
			want      int
		}{
			{"new", "missing", 0},
			{"retry", archive[n-1].ID, 1},
		} {
			b.Run(fmt.Sprintf("%s/%d", tc.name, n), func(b *testing.B) {
				b.ReportAllocs()
				for b.Loop() {
					got, err := p.messagesWithKey(mail.DedupKeyMetadataKey, tc.key, true)
					if err != nil || len(got) != tc.want {
						b.Fatalf("got %d matches, err %v, want %d", len(got), err, tc.want)
					}
				}
			})
		}
	}
}

// BenchmarkArchiveMany measures the cost of an N-message eager-delete path
// relative to N single-id Archive calls. Both paths run on a memstore, so
// the bench isolates the bookkeeping cost of per-id Archive (Get + type
// check + Delete). This bench exists primarily as a regression guard; the
// real acceptance target is measured against BdStore, not memstore.
func BenchmarkArchiveMany(b *testing.B) {
	for _, n := range []int{20, 200} {
		b.Run(benchName("ArchiveMany", n), func(b *testing.B) {
			runArchiveManyBench(b, n, true)
		})
		b.Run(benchName("SingleIdLoop", n), func(b *testing.B) {
			runArchiveManyBench(b, n, false)
		})
	}
}

func runArchiveManyBench(b *testing.B, n int, batch bool) {
	b.Helper()
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		b.StopTimer()
		p, ids := benchSetup(b, n)
		b.StartTimer()
		if batch {
			if _, err := p.ArchiveMany(ids); err != nil {
				b.Fatalf("ArchiveMany: %v", err)
			}
			continue
		}
		for _, id := range ids {
			if err := p.Archive(id); err != nil {
				b.Fatalf("Archive %s: %v", id, err)
			}
		}
	}
}

func benchSetup(b *testing.B, n int) (*Provider, []string) {
	b.Helper()
	store := beads.NewMemStore()
	p := New(store)
	ids := make([]string, 0, n)
	for i := 0; i < n; i++ {
		m, err := p.Send("alice", "bob", "", "bench")
		if err != nil {
			b.Fatalf("Send: %v", err)
		}
		ids = append(ids, m.ID)
	}
	return p, ids
}

func benchName(base string, n int) string {
	switch n {
	case 20:
		return base + "_N20"
	case 200:
		return base + "_N200"
	default:
		return base
	}
}
