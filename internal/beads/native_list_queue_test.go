package beads

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	beadslib "github.com/steveyegge/beads"
)

func TestNativeListQueueCancellationKeepsActiveReadOwnership(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		entered := make(chan struct{}, 3)
		release := make(chan struct{})
		var calls atomic.Int32
		storage := &nativeDoltStorageSpy{searchIssues: func(context.Context, string, beadslib.IssueFilter) ([]*beadslib.Issue, error) {
			calls.Add(1)
			entered <- struct{}{}
			<-release
			return nil, nil
		}}
		store := newNativeDoltStoreForTest(storage)
		holderContext, cancelHolder := context.WithCancel(context.Background())
		defer cancelHolder()
		holderDone := make(chan error, 1)
		go func() {
			_, err := store.ListWithQueueContext(holderContext, ListQuery{Label: "holder"})
			holderDone <- err
		}()
		<-entered
		waitContext, cancelWait := context.WithCancel(context.Background())
		waitDone := make(chan error, 1)
		reader := HandlesFor(WithListQueueContext(waitContext, NewCachingStore(store, nil))).Live
		go func() { _, err := reader.List(ListQuery{Label: "abandoned"}); waitDone <- err }()
		synctest.Wait()
		cancelWait()
		if err := <-waitDone; !errors.Is(err, context.Canceled) {
			t.Errorf("queued read error=%v", err)
		}
		cancelHolder()
		nextDone := make(chan error, 1)
		go func() { _, err := store.List(ListQuery{Label: "next"}); nextDone <- err }()
		synctest.Wait()
		if calls.Load() != 1 {
			t.Errorf("caller cancellation released an active read's gate: calls=%d", calls.Load())
		}
		close(release)
		if err := <-holderDone; err != nil {
			t.Error(err)
		}
		if err := <-nextDone; err != nil {
			t.Error(err)
		}
		if calls.Load() != 2 {
			t.Errorf("abandoned queued read reached storage: calls=%d", calls.Load())
		}
	})
}

func TestNativeListWithQueueContextCancellationFreesReadSlot(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		enteredFirst := make(chan struct{}, 1)
		releaseFirst := make(chan struct{})
		defer close(releaseFirst)

		var calls atomic.Int32
		storage := &nativeDoltStorageSpy{
			searchIssues: func(ctx context.Context, _ string, _ beadslib.IssueFilter) ([]*beadslib.Issue, error) {
				call := calls.Add(1)
				if call == 1 {
					enteredFirst <- struct{}{}
					select {
					case <-ctx.Done():
						return nil, ctx.Err()
					case <-releaseFirst:
						return nil, nil
					}
				}
				return []*beadslib.Issue{
					{ID: "gc-second", Title: "second", Status: beadslib.StatusOpen, IssueType: beadslib.TypeTask, Priority: 2, Labels: []string{"second"}},
				}, nil
			},
		}
		store := newNativeDoltStoreForTest(storage)

		firstCtx, cancelFirst := context.WithCancel(context.Background())
		defer cancelFirst()
		firstDone := make(chan error, 1)
		go func() {
			_, err := store.ListWithQueueContext(firstCtx, ListQuery{Label: "first"})
			firstDone <- err
		}()
		<-enteredFirst

		secondDone := make(chan struct {
			items []Bead
			err   error
		}, 1)
		go func() {
			items, err := store.List(ListQuery{Label: "second"})
			secondDone <- struct {
				items []Bead
				err   error
			}{items: items, err: err}
		}()
		synctest.Wait()

		cancelFirst()
		select {
		case err := <-firstDone:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("canceled first list error = %v, want context.Canceled", err)
			}
		case <-time.After(time.Second):
			t.Fatal("canceled list did not abort in-flight read and leave read slot within 1s")
		}

		select {
		case res := <-secondDone:
			if res.err != nil {
				t.Fatalf("second list error = %v, want nil", res.err)
			}
			if len(res.items) != 1 || res.items[0].ID != "gc-second" {
				t.Fatalf("second list items = %#v, want [gc-second]", res.items)
			}
		case <-time.After(time.Second):
			t.Fatal("second list did not proceed within 1s after first list was canceled")
		}
	})
}

func TestNativeListWithQueueContextCancellationAbortsReconnectAndFreesReadSlot(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		enteredReopen := make(chan struct{}, 1)
		releaseReopen := make(chan struct{})

		var calls atomic.Int32
		storage := &nativeDoltStorageSpy{
			searchIssues: func(context.Context, string, beadslib.IssueFilter) ([]*beadslib.Issue, error) {
				if calls.Add(1) == 1 {
					return nil, errors.New("begin read tx: invalid connection")
				}
				return []*beadslib.Issue{
					{ID: "gc-after-cancel", Title: "ok", Status: beadslib.StatusOpen, IssueType: beadslib.TypeTask, Priority: 2, Labels: []string{"second"}},
				}, nil
			},
		}
		store := newNativeDoltStoreForTest(storage)
		store.reopen = func(ctx context.Context) (beadslib.Storage, error) {
			enteredReopen <- struct{}{}
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-releaseReopen:
				return storage, nil
			}
		}

		firstCtx, cancelFirst := context.WithCancel(context.Background())
		defer cancelFirst()
		firstDone := make(chan error, 1)
		go func() {
			_, err := store.ListWithQueueContext(firstCtx, ListQuery{Label: "first"})
			firstDone <- err
		}()
		<-enteredReopen

		secondDone := make(chan error, 1)
		go func() {
			items, err := store.List(ListQuery{Label: "second"})
			if err == nil && (len(items) != 1 || items[0].ID != "gc-after-cancel") {
				err = errors.New("unexpected items from second list")
			}
			secondDone <- err
		}()
		defer func() {
			close(releaseReopen)
			<-firstDone
			<-secondDone
		}()
		synctest.Wait()

		cancelFirst()
		select {
		case err := <-firstDone:
			firstDone <- err
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("canceled reconnect list error = %v, want context.Canceled", err)
			}
		case <-time.After(time.Second):
			t.Fatal("canceled list did not abort reconnect loop within 1s")
		}

		select {
		case err := <-secondDone:
			secondDone <- err
			if err != nil {
				t.Fatalf("second list error = %v, want nil", err)
			}
		case <-time.After(time.Second):
			t.Fatal("second list did not proceed within 1s after canceled reconnect left slot")
		}
	})
}

func TestCachingStoreListWithQueueContextCancellationFreesBackingReadSlot(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		enteredFirst := make(chan struct{}, 1)
		releaseFirst := make(chan struct{})
		defer close(releaseFirst)

		var includeClosedCalls atomic.Int32
		storage := &nativeDoltStorageSpy{
			searchIssues: func(ctx context.Context, _ string, filter beadslib.IssueFilter) ([]*beadslib.Issue, error) {
				// Prime performs an active-only scan (ExcludeStatus contains StatusClosed);
				// let Prime succeed immediately, then hold the first IncludeClosed lookup.
				if len(filter.ExcludeStatus) > 0 {
					return []*beadslib.Issue{
						{ID: "gc-open", Title: "open", Status: beadslib.StatusOpen, IssueType: beadslib.TypeTask, Priority: 2, Labels: []string{"extmsg:conv"}},
					}, nil
				}
				if includeClosedCalls.Add(1) == 1 {
					enteredFirst <- struct{}{}
					select {
					case <-ctx.Done():
						return nil, ctx.Err()
					case <-releaseFirst:
						return nil, nil
					}
				}
				return []*beadslib.Issue{
					{ID: "gc-open", Title: "open", Status: beadslib.StatusOpen, IssueType: beadslib.TypeTask, Priority: 2, Labels: []string{"extmsg:conv"}},
				}, nil
			},
		}
		native := newNativeDoltStoreForTest(storage)
		cache := NewCachingStoreForTest(native, nil)
		if err := cache.Prime(context.Background()); err != nil {
			t.Fatalf("Prime: %v", err)
		}

		firstCtx, cancelFirst := context.WithCancel(context.Background())
		defer cancelFirst()
		firstDone := make(chan error, 1)
		go func() {
			_, err := ListWithQueueContext(firstCtx, cache, ListQuery{Label: "extmsg:conv", IncludeClosed: true})
			firstDone <- err
		}()
		<-enteredFirst

		secondDone := make(chan error, 1)
		go func() {
			items, err := ListWithQueueContext(context.Background(), cache, ListQuery{Label: "extmsg:conv", IncludeClosed: true})
			if err == nil && (len(items) != 1 || items[0].ID != "gc-open") {
				err = errors.New("unexpected items from second cached include-closed list")
			}
			secondDone <- err
		}()
		synctest.Wait()

		cancelFirst()
		select {
		case err := <-firstDone:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("canceled cached include-closed list error = %v, want context.Canceled", err)
			}
		case <-time.After(time.Second):
			t.Fatal("canceled cached include-closed list did not leave backing read slot within 1s")
		}

		select {
		case err := <-secondDone:
			if err != nil {
				t.Fatalf("second cached list error = %v, want nil", err)
			}
		case <-time.After(time.Second):
			t.Fatal("second cached list did not proceed within 1s after first list was canceled")
		}
	})
}

func TestCachingStoreListContextPropagatesToBackingPaths(t *testing.T) {
	queries := []struct {
		name  string
		prime bool
		query ListQuery
	}{
		{name: "live query", prime: true, query: ListQuery{Label: "extmsg:conv", Live: true}},
		{name: "closed status query", prime: true, query: ListQuery{Label: "extmsg:conv", Status: "closed"}},
		{name: "include closed merge", prime: true, query: ListQuery{Label: "extmsg:conv", IncludeClosed: true}},
		{name: "unprimed cache fallback", prime: false, query: ListQuery{Label: "extmsg:conv"}},
	}
	for _, tc := range queries {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				entered := make(chan struct{}, 1)
				release := make(chan struct{})
				defer close(release)

				var backingCalls atomic.Int32
				storage := &nativeDoltStorageSpy{
					searchIssues: func(ctx context.Context, _ string, filter beadslib.IssueFilter) ([]*beadslib.Issue, error) {
						if tc.prime && len(filter.ExcludeStatus) > 0 && backingCalls.Load() == 0 && len(filter.Labels) == 0 {
							return []*beadslib.Issue{
								{ID: "gc-open", Title: "open", Status: beadslib.StatusOpen, IssueType: beadslib.TypeTask, Priority: 2, Labels: []string{"extmsg:conv"}},
							}, nil
						}
						if backingCalls.Add(1) == 1 {
							entered <- struct{}{}
							select {
							case <-ctx.Done():
								return nil, ctx.Err()
							case <-release:
								return nil, nil
							}
						}
						return []*beadslib.Issue{
							{ID: "gc-second", Title: "second", Status: beadslib.StatusOpen, IssueType: beadslib.TypeTask, Priority: 2, Labels: []string{"second"}},
						}, nil
					},
				}
				native := newNativeDoltStoreForTest(storage)
				cache := NewCachingStoreForTest(native, nil)
				if tc.prime {
					if err := cache.Prime(context.Background()); err != nil {
						t.Fatalf("Prime: %v", err)
					}
				}

				reqCtx, cancelReq := context.WithTimeout(context.Background(), 200*time.Millisecond)
				defer cancelReq()
				firstDone := make(chan error, 1)
				go func() {
					_, err := cache.ListContext(reqCtx, tc.query)
					firstDone <- err
				}()
				<-entered

				secondDone := make(chan error, 1)
				go func() {
					items, err := native.List(ListQuery{Label: "second"})
					if err == nil && (len(items) != 1 || items[0].ID != "gc-second") {
						err = errors.New("unexpected items from second list")
					}
					secondDone <- err
				}()
				synctest.Wait()

				select {
				case err := <-firstDone:
					if !errors.Is(err, context.DeadlineExceeded) {
						t.Fatalf("ListContext error = %v, want context.DeadlineExceeded", err)
					}
				case <-time.After(time.Second):
					t.Fatal("ListContext did not honor caller deadline")
				}
				select {
				case err := <-secondDone:
					if err != nil {
						t.Fatalf("second list error = %v, want nil", err)
					}
				case <-time.After(time.Second):
					t.Fatal("second list did not proceed after timed-out ListContext left slot")
				}
			})
		})
	}
}
