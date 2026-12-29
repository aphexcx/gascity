package session

import (
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/beads"
)

func TestExplicitWakeUnserved(t *testing.T) {
	at := func(minute int) string {
		return time.Date(2026, 12, 29, 8, minute, 0, 0, time.UTC).Format(time.RFC3339)
	}
	for _, tc := range []struct {
		name string
		info Info
		want bool
	}{
		{"no request", Info{SleptAt: at(10)}, false},
		{"another cause", Info{WakeRequest: "attach", WakeRequestedAt: at(20), SleptAt: at(10)}, false},
		{"after the sleep", Info{WakeRequest: "explicit", WakeRequestedAt: at(20), SleptAt: at(10)}, true},
		{"in the second of the sleep", Info{WakeRequest: "explicit", WakeRequestedAt: at(10), SleptAt: at(10)}, true},
		{"before the sleep", Info{WakeRequest: "explicit", WakeRequestedAt: at(5), SleptAt: at(10)}, false},
		{"no time of the request", Info{WakeRequest: "explicit", SleptAt: at(10)}, true},
		{"no time of a sleep", Info{WakeRequest: "explicit", WakeRequestedAt: at(5)}, true},
		{"while the runtime stops", Info{WakeRequest: "explicit", WakeRequestedAt: at(9), CreationCompleteAt: at(1), DrainAt: at(8), SleptAt: at(10)}, true},
		{"before the runtime stops", Info{WakeRequest: "explicit", WakeRequestedAt: at(7), CreationCompleteAt: at(1), DrainAt: at(8), SleptAt: at(10)}, false},
		{"before the runtime stops, sleep not yet recorded", Info{WakeRequest: "explicit", WakeRequestedAt: at(17), CreationCompleteAt: at(11), DrainAt: at(18), SleptAt: at(10)}, false},
		{"a drain of an earlier run", Info{WakeRequest: "explicit", WakeRequestedAt: at(15), CreationCompleteAt: at(11), DrainAt: at(8), SleptAt: at(20)}, false},
		{"runtime gone without a recorded sleep", Info{WakeRequest: "explicit", WakeRequestedAt: at(15), CreationCompleteAt: at(11), DrainAt: at(8), SleptAt: at(10)}, true},
		{"drain in the second of the start", Info{WakeRequest: "explicit", WakeRequestedAt: at(11), CreationCompleteAt: at(11), DrainAt: at(11), SleptAt: at(12)}, true},
		{"before a suspend, which clears slept_at", Info{WakeRequest: "explicit", WakeRequestedAt: at(5), CreationCompleteAt: at(1), SuspendedAt: at(10)}, false},
		{"after a suspend", Info{WakeRequest: "explicit", WakeRequestedAt: at(15), CreationCompleteAt: at(1), SuspendedAt: at(10)}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := ExplicitWakeUnserved(tc.info); got != tc.want {
				t.Fatalf("ExplicitWakeUnserved = %v, want %v", got, tc.want)
			}
		})
	}
}

// A request that an earlier awake interval served is still on the row. The next
// one has to replace it, or nobody can tell that somebody asked again.
func TestRequestWakeOnlyRecordsAnewAfterAServedRequest(t *testing.T) {
	row := wakeTestSessionBead("sess-asleep", "open", map[string]string{
		"sleep_reason": "idle", "wake_request": "explicit", "wake_requested_at": "2026-12-29T08:05:00Z", "slept_at": "2026-12-29T08:10:00Z",
	})
	store := NewStore(beads.SessionStore{Store: beads.NewMemStoreFrom(0, []beads.Bead{row}, nil)})
	now := time.Date(2026, 12, 29, 8, 20, 0, 0, time.UTC)
	res, err := store.RequestWakeOnly(row.ID, now)
	if err != nil || !res.Recorded || res.AlreadyRequested {
		t.Fatalf("RequestWakeOnly = %+v, %v, want a new request", res, err)
	}
	info, err := store.Get(row.ID)
	if err != nil || info.WakeRequestedAt != now.Format(time.RFC3339) || !ExplicitWakeUnserved(info) {
		t.Fatalf("row = %q, %v, want the time of the new request", info.WakeRequestedAt, err)
	}
}
