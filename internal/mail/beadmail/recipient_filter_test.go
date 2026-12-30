package beadmail

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"sort"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/mail"
	"github.com/gastownhall/gascity/internal/session"
	beadslib "github.com/steveyegge/beads"
)

type recordedMessageSearch struct {
	assignee      *string
	loadedIDs     []string
	loadedTargets []string
}

// recordingNativeMailStorage is an in-memory beadslib.Storage test double that
// filters SearchIssues strictly by IssueFilter (mirroring the Dolt backend) and
// records every message-type SearchIssues filter and every returned issue row
// before NativeDoltStore runs Go-side ApplyListQuery.
type recordingNativeMailStorage struct {
	beads.NativeStorage
	issues          []*beadslib.Issue
	messageSearches []recordedMessageSearch
}

func (s *recordingNativeMailStorage) addBead(b beads.Bead) error {
	var rawMeta json.RawMessage
	if len(b.Metadata) > 0 {
		data, err := json.Marshal(b.Metadata)
		if err != nil {
			return err
		}
		rawMeta = data
	}
	status := beadslib.Status(b.Status)
	if status == "" {
		status = beadslib.StatusOpen
	}
	priority := 2
	if b.Priority != nil {
		priority = *b.Priority
	}
	s.issues = append(s.issues, &beadslib.Issue{
		ID:          b.ID,
		Title:       b.Title,
		Description: b.Description,
		Status:      status,
		IssueType:   beadslib.IssueType(b.Type),
		Assignee:    b.Assignee,
		Sender:      b.From,
		Priority:    priority,
		CreatedAt:   b.CreatedAt,
		Labels:      append([]string(nil), b.Labels...),
		Metadata:    rawMeta,
		Ephemeral:   b.Ephemeral,
		NoHistory:   b.NoHistory,
	})
	return nil
}

func (s *recordingNativeMailStorage) resetMessageSearches() {
	s.messageSearches = nil
}

func (s *recordingNativeMailStorage) GetIssue(_ context.Context, id string) (*beadslib.Issue, error) {
	for _, iss := range s.issues {
		if iss.ID == id {
			return cloneRecordedIssue(iss), nil
		}
	}
	return nil, errors.New("not found: issue " + id)
}

func (s *recordingNativeMailStorage) SearchIssues(_ context.Context, _ string, filter beadslib.IssueFilter) ([]*beadslib.Issue, error) {
	var out []*beadslib.Issue
	for _, iss := range s.issues {
		if !issueMatchesNativeFilter(iss, filter) {
			continue
		}
		out = append(out, cloneRecordedIssue(iss))
	}
	if filter.IssueType != nil && string(*filter.IssueType) == messageBeadType {
		rec := recordedMessageSearch{}
		if filter.Assignee != nil {
			a := *filter.Assignee
			rec.assignee = &a
		}
		for _, iss := range out {
			rec.loadedIDs = append(rec.loadedIDs, iss.ID)
			rec.loadedTargets = append(rec.loadedTargets, iss.Assignee)
		}
		s.messageSearches = append(s.messageSearches, rec)
	}
	return out, nil
}

func (s *recordingNativeMailStorage) Close() error { return nil }

func cloneRecordedIssue(iss *beadslib.Issue) *beadslib.Issue {
	cp := *iss
	cp.Labels = append([]string(nil), iss.Labels...)
	cp.Metadata = append(json.RawMessage(nil), iss.Metadata...)
	cp.Dependencies = append([]*beadslib.Dependency(nil), iss.Dependencies...)
	return &cp
}

func issueMatchesNativeFilter(iss *beadslib.Issue, filter beadslib.IssueFilter) bool {
	if filter.Status != nil && iss.Status != *filter.Status {
		return false
	}
	if len(filter.Statuses) > 0 && !slices.Contains(filter.Statuses, iss.Status) {
		return false
	}
	if len(filter.ExcludeStatus) > 0 && slices.Contains(filter.ExcludeStatus, iss.Status) {
		return false
	}
	if filter.IssueType != nil && iss.IssueType != *filter.IssueType {
		return false
	}
	if filter.Ephemeral != nil && iss.Ephemeral != *filter.Ephemeral {
		return false
	}
	if filter.SkipWisps && iss.Ephemeral {
		return false
	}
	if filter.Assignee != nil && iss.Assignee != *filter.Assignee {
		return false
	}
	if len(filter.IDs) > 0 && !slices.Contains(filter.IDs, iss.ID) {
		return false
	}
	for _, label := range filter.Labels {
		if !slices.Contains(iss.Labels, label) {
			return false
		}
	}
	for _, label := range filter.ExcludeLabels {
		if slices.Contains(iss.Labels, label) {
			return false
		}
	}
	if len(filter.MetadataFields) > 0 {
		var meta map[string]any
		if len(iss.Metadata) == 0 || json.Unmarshal(iss.Metadata, &meta) != nil {
			return false
		}
		for k, want := range filter.MetadataFields {
			got, ok := meta[k]
			if !ok || fmt.Sprint(got) != want {
				return false
			}
		}
	}
	return true
}

func seedReferenceAndNativeStores(t *testing.T, fixtures []beads.Bead) (*Provider, *Provider, *recordingNativeMailStorage, []string) {
	t.Helper()
	mem := beads.NewMemStore()
	storage := &recordingNativeMailStorage{}
	ids := make([]string, 0, len(fixtures))
	for _, b := range fixtures {
		created, err := mem.Create(b)
		if err != nil {
			t.Fatalf("mem.Create(%s): %v", b.Title, err)
		}
		if err := storage.addBead(created); err != nil {
			t.Fatalf("storage.addBead(%s): %v", created.ID, err)
		}
		ids = append(ids, created.ID)
	}
	native := beads.NewNativeDoltStoreWithStorage(storage, "test")
	return New(mem), New(native), storage, ids
}

func sortedMessages(msgs []mail.Message) []mail.Message {
	out := append([]mail.Message(nil), msgs...)
	sort.Slice(out, func(i, j int) bool {
		if out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].ID < out[j].ID
		}
		return out[i].CreatedAt.Before(out[j].CreatedAt)
	})
	return out
}

func assertNoOtherRecipientRowsLoaded(t *testing.T, op string, searches []recordedMessageSearch, allowedRoutes []string) {
	t.Helper()
	if len(searches) == 0 {
		t.Fatalf("%s: expected at least one message SearchIssues call", op)
	}
	for i, call := range searches {
		if call.assignee == nil {
			t.Fatalf("%s: message SearchIssues call %d had nil Assignee (loaded %d rows: targets=%v)", op, i, len(call.loadedIDs), call.loadedTargets)
		}
		if !slices.Contains(allowedRoutes, *call.assignee) {
			t.Fatalf("%s: message SearchIssues call %d queried unexpected assignee %q (allowed %v)", op, i, *call.assignee, allowedRoutes)
		}
		for j, target := range call.loadedTargets {
			if !slices.Contains(allowedRoutes, target) {
				t.Fatalf("%s: message SearchIssues call %d loaded unrelated row %s for assignee %q (allowed %v)", op, i, call.loadedIDs[j], target, allowedRoutes)
			}
		}
	}
}

func TestMailReadRecipientWithRouteAliases(t *testing.T) {
	base := time.Date(2026, 7, 2, 12, 0, 0, 0, time.UTC)
	mem := beads.NewMemStore()
	storage := &recordingNativeMailStorage{}
	seed := func(b beads.Bead) beads.Bead {
		t.Helper()
		created, err := mem.Create(b)
		if err != nil {
			t.Fatalf("mem.Create(%s): %v", b.Title, err)
		}
		if err := storage.addBead(created); err != nil {
			t.Fatalf("storage.addBead(%s): %v", created.ID, err)
		}
		return created
	}
	sess := seed(beads.Bead{
		Title:     "sky session",
		Type:      session.BeadType,
		Status:    "open",
		Labels:    []string{session.LabelSession},
		CreatedAt: base,
		Metadata: map[string]string{
			"alias":         "sky",
			"alias_history": "mayor,witness",
			"session_name":  "runtime-sky",
		},
	})
	for _, b := range []beads.Bead{
		{Title: "current", Description: "via current alias", Type: "message", Status: "open", Assignee: "sky", From: "human", CreatedAt: base.Add(1 * time.Second), Labels: []string{"thread:t1"}, Ephemeral: true},
		{Title: "session id", Description: "via session id", Type: "message", Status: "open", Assignee: sess.ID, From: "human", CreatedAt: base.Add(2 * time.Second), Labels: []string{"thread:t2"}, Ephemeral: true},
		{Title: "runtime", Description: "via runtime name", Type: "message", Status: "open", Assignee: "runtime-sky", From: "human", CreatedAt: base.Add(3 * time.Second), Labels: []string{"thread:t3"}, Ephemeral: true},
		{Title: "historical", Description: "via historical alias", Type: "message", Status: "open", Assignee: "mayor", From: "human", CreatedAt: base.Add(4 * time.Second), Labels: []string{"thread:t4"}, Ephemeral: true},
		{Title: "already read", Description: "read via witness", Type: "message", Status: "open", Assignee: "witness", From: "human", CreatedAt: base.Add(5 * time.Second), Labels: []string{"thread:t5", "read"}, Metadata: map[string]string{"mail.read": "true"}, Ephemeral: true},
		{Title: "unrelated 1", Description: "for other worker", Type: "message", Status: "open", Assignee: "other-worker", From: "human", CreatedAt: base.Add(7 * time.Second), Labels: []string{"thread:t6"}, Ephemeral: true},
		{Title: "unrelated 2", Description: "for human", Type: "message", Status: "open", Assignee: "human", From: "worker-x", CreatedAt: base.Add(8 * time.Second), Labels: []string{"thread:t7"}, Ephemeral: true},
	} {
		seed(b)
	}
	archived, err := mem.Create(beads.Bead{Title: "archived", Description: "closed mail", Type: "message", Assignee: "sky", From: "human", CreatedAt: base.Add(6 * time.Second), Ephemeral: true})
	if err != nil {
		t.Fatalf("mem.Create(archived): %v", err)
	}
	if err := mem.Close(archived.ID); err != nil {
		t.Fatalf("mem.Close(archived): %v", err)
	}
	archived.Status = "closed"
	if err := storage.addBead(archived); err != nil {
		t.Fatalf("storage.addBead(archived): %v", err)
	}
	ref := New(mem)
	gotProvider := New(beads.NewNativeDoltStoreWithStorage(storage, "test"))
	allowedRoutes := []string{"sky", sess.ID, "runtime-sky", "mayor", "witness"}

	t.Run("Inbox", func(t *testing.T) {
		want, err := ref.Inbox("sky")
		if err != nil {
			t.Fatalf("ref.Inbox: %v", err)
		}
		storage.resetMessageSearches()
		got, err := gotProvider.Inbox("sky")
		if err != nil {
			t.Fatalf("native.Inbox: %v", err)
		}
		if !reflect.DeepEqual(sortedMessages(got), sortedMessages(want)) {
			t.Fatalf("Inbox mismatch:\ngot:  %+v\nwant: %+v", sortedMessages(got), sortedMessages(want))
		}
		if len(got) != 4 {
			t.Fatalf("Inbox len = %d, want 4", len(got))
		}
		assertNoOtherRecipientRowsLoaded(t, "Inbox", storage.messageSearches, allowedRoutes)
	})

	t.Run("InboxRecipients", func(t *testing.T) {
		want, err := ref.InboxRecipients([]string{"sky", "mayor"})
		if err != nil {
			t.Fatalf("ref.InboxRecipients: %v", err)
		}
		storage.resetMessageSearches()
		got, err := gotProvider.InboxRecipients([]string{"sky", "mayor"})
		if err != nil {
			t.Fatalf("native.InboxRecipients: %v", err)
		}
		if !reflect.DeepEqual(sortedMessages(got), sortedMessages(want)) {
			t.Fatalf("InboxRecipients mismatch:\ngot:  %+v\nwant: %+v", sortedMessages(got), sortedMessages(want))
		}
		assertNoOtherRecipientRowsLoaded(t, "InboxRecipients", storage.messageSearches, allowedRoutes)
	})

	t.Run("Count", func(t *testing.T) {
		wantTotal, wantUnread, err := ref.Count("sky")
		if err != nil {
			t.Fatalf("ref.Count: %v", err)
		}
		storage.resetMessageSearches()
		gotTotal, gotUnread, err := gotProvider.Count("sky")
		if err != nil {
			t.Fatalf("native.Count: %v", err)
		}
		if gotTotal != wantTotal || gotUnread != wantUnread || gotTotal != 5 || gotUnread != 4 {
			t.Fatalf("Count = (%d,%d), want (%d,%d)", gotTotal, gotUnread, wantTotal, wantUnread)
		}
		assertNoOtherRecipientRowsLoaded(t, "Count", storage.messageSearches, allowedRoutes)
	})

	t.Run("Check", func(t *testing.T) {
		want, err := ref.Check("sky")
		if err != nil {
			t.Fatalf("ref.Check: %v", err)
		}
		storage.resetMessageSearches()
		got, err := gotProvider.Check("sky")
		if err != nil {
			t.Fatalf("native.Check: %v", err)
		}
		if !reflect.DeepEqual(sortedMessages(got), sortedMessages(want)) {
			t.Fatalf("Check mismatch:\ngot:  %+v\nwant: %+v", sortedMessages(got), sortedMessages(want))
		}
		assertNoOtherRecipientRowsLoaded(t, "Check", storage.messageSearches, allowedRoutes)
	})

	t.Run("CheckRecipients", func(t *testing.T) {
		want, err := ref.CheckRecipients([]string{"sky", "mayor"})
		if err != nil {
			t.Fatalf("ref.CheckRecipients: %v", err)
		}
		storage.resetMessageSearches()
		got, err := gotProvider.CheckRecipients([]string{"sky", "mayor"})
		if err != nil {
			t.Fatalf("native.CheckRecipients: %v", err)
		}
		if !reflect.DeepEqual(sortedMessages(got), sortedMessages(want)) {
			t.Fatalf("CheckRecipients mismatch:\ngot:  %+v\nwant: %+v", sortedMessages(got), sortedMessages(want))
		}
		assertNoOtherRecipientRowsLoaded(t, "CheckRecipients", storage.messageSearches, allowedRoutes)
	})
}

func TestMailReadMetadataReadOverride(t *testing.T) {
	base := time.Date(2026, 7, 2, 13, 0, 0, 0, time.UTC)
	mem := beads.NewMemStore()
	storage := &recordingNativeMailStorage{}
	seed := func(b beads.Bead) beads.Bead {
		t.Helper()
		created, err := mem.Create(b)
		if err != nil {
			t.Fatalf("mem.Create(%s): %v", b.Title, err)
		}
		if err := storage.addBead(created); err != nil {
			t.Fatalf("storage.addBead(%s): %v", created.ID, err)
		}
		return created
	}
	sess := seed(beads.Bead{
		Title:     "sky session",
		Type:      session.BeadType,
		Status:    "open",
		Labels:    []string{session.LabelSession},
		CreatedAt: base,
		Metadata: map[string]string{
			"alias":         "sky",
			"alias_history": "mayor",
		},
	})
	metaFalseMsg := seed(beads.Bead{
		// Has "read" label, overridden to unread by mail.read="false" metadata.
		Title:       "meta false overrides read label",
		Description: "override false",
		Type:        "message",
		Status:      "open",
		Assignee:    "sky",
		From:        "human",
		CreatedAt:   base.Add(1 * time.Second),
		Labels:      []string{"thread:ov1", "read"},
		Metadata:    map[string]string{"mail.read": "false"},
		Ephemeral:   true,
	})
	metaTrueMsg := seed(beads.Bead{
		// No "read" label, overridden to read by mail.read="true" metadata.
		Title:       "meta true overrides absent read label",
		Description: "override true",
		Type:        "message",
		Status:      "open",
		Assignee:    "mayor",
		From:        "human",
		CreatedAt:   base.Add(2 * time.Second),
		Labels:      []string{"thread:ov2"},
		Metadata:    map[string]string{"mail.read": "true"},
		Ephemeral:   true,
	})
	seed(beads.Bead{
		Title:       "plain unread",
		Description: "unread",
		Type:        "message",
		Status:      "open",
		Assignee:    sess.ID,
		From:        "human",
		CreatedAt:   base.Add(3 * time.Second),
		Labels:      []string{"thread:ov3"},
		Ephemeral:   true,
	})
	seed(beads.Bead{
		Title:       "unrelated",
		Description: "other recipient mail",
		Type:        "message",
		Status:      "open",
		Assignee:    "other-worker",
		From:        "human",
		CreatedAt:   base.Add(4 * time.Second),
		Labels:      []string{"thread:ov4"},
		Ephemeral:   true,
	})

	ref := New(mem)
	gotProvider := New(beads.NewNativeDoltStoreWithStorage(storage, "test"))
	allowedRoutes := []string{"sky", sess.ID, "mayor"}

	t.Run("Inbox", func(t *testing.T) {
		want, err := ref.Inbox("sky")
		if err != nil {
			t.Fatalf("ref.Inbox: %v", err)
		}
		storage.resetMessageSearches()
		got, err := gotProvider.Inbox("sky")
		if err != nil {
			t.Fatalf("native.Inbox: %v", err)
		}
		if !reflect.DeepEqual(sortedMessages(got), sortedMessages(want)) {
			t.Fatalf("Inbox mismatch:\ngot:  %+v\nwant: %+v", sortedMessages(got), sortedMessages(want))
		}
		assertNoOtherRecipientRowsLoaded(t, "Inbox", storage.messageSearches, allowedRoutes)
	})

	t.Run("Count", func(t *testing.T) {
		wantTotal, wantUnread, err := ref.Count("sky")
		if err != nil {
			t.Fatalf("ref.Count: %v", err)
		}
		storage.resetMessageSearches()
		gotTotal, gotUnread, err := gotProvider.Count("sky")
		if err != nil {
			t.Fatalf("native.Count: %v", err)
		}
		if gotTotal != wantTotal || gotUnread != wantUnread {
			t.Fatalf("Count = (%d,%d), want (%d,%d)", gotTotal, gotUnread, wantTotal, wantUnread)
		}
		assertNoOtherRecipientRowsLoaded(t, "Count", storage.messageSearches, allowedRoutes)
	})

	t.Run("Check", func(t *testing.T) {
		want, err := ref.Check("sky")
		if err != nil {
			t.Fatalf("ref.Check: %v", err)
		}
		storage.resetMessageSearches()
		got, err := gotProvider.Check("sky")
		if err != nil {
			t.Fatalf("native.Check: %v", err)
		}
		if !reflect.DeepEqual(sortedMessages(got), sortedMessages(want)) {
			t.Fatalf("Check mismatch:\ngot:  %+v\nwant: %+v", sortedMessages(got), sortedMessages(want))
		}
		assertNoOtherRecipientRowsLoaded(t, "Check", storage.messageSearches, allowedRoutes)
	})

	t.Run("All preserves mail.read override", func(t *testing.T) {
		want, err := ref.All("sky")
		if err != nil {
			t.Fatalf("ref.All: %v", err)
		}
		storage.resetMessageSearches()
		got, err := gotProvider.All("sky")
		if err != nil {
			t.Fatalf("native.All: %v", err)
		}
		if !reflect.DeepEqual(sortedMessages(got), sortedMessages(want)) {
			t.Fatalf("All mismatch:\ngot:  %+v\nwant: %+v", sortedMessages(got), sortedMessages(want))
		}
		byID := make(map[string]mail.Message, len(got))
		for _, m := range got {
			byID[m.ID] = m
		}
		if byID[metaFalseMsg.ID].Read {
			t.Fatal("metaFalseMsg Read = true, want false from mail.read override")
		}
		if !byID[metaTrueMsg.ID].Read {
			t.Fatal("metaTrueMsg Read = false, want true from mail.read override")
		}
		assertNoOtherRecipientRowsLoaded(t, "All", storage.messageSearches, allowedRoutes)
	})
}

func TestMailReadRecipientWithNoMail(t *testing.T) {
	base := time.Date(2026, 7, 2, 14, 0, 0, 0, time.UTC)
	fixtures := []beads.Bead{
		{
			ID:        "sess-quiet",
			Title:     "quiet session",
			Type:      session.BeadType,
			Status:    "open",
			Labels:    []string{session.LabelSession},
			CreatedAt: base,
			Metadata: map[string]string{
				"alias":         "quiet-worker",
				"alias_history": "quiet-old",
			},
		},
		{ID: "msg-other-1", Title: "for mayor", Description: "mayor mail", Type: "message", Status: "open", Assignee: "mayor", From: "human", CreatedAt: base.Add(1 * time.Second), Labels: []string{"thread:o1"}, Ephemeral: true},
		{ID: "msg-other-2", Title: "for human", Description: "human mail", Type: "message", Status: "open", Assignee: "human", From: "worker-a", CreatedAt: base.Add(2 * time.Second), Labels: []string{"thread:o2"}, Ephemeral: true},
	}

	ref, gotProvider, storage, ids := seedReferenceAndNativeStores(t, fixtures)
	quietSessID := ids[0]

	cases := []struct {
		name          string
		recipient     string
		allowedRoutes []string
	}{
		{name: "unaliased recipient", recipient: "nobody", allowedRoutes: []string{"nobody"}},
		{name: "aliased session", recipient: "quiet-worker", allowedRoutes: []string{"quiet-worker", quietSessID, "quiet-old"}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			wantInbox, err := ref.Inbox(tc.recipient)
			if err != nil {
				t.Fatalf("ref.Inbox: %v", err)
			}
			storage.resetMessageSearches()
			gotInbox, err := gotProvider.Inbox(tc.recipient)
			if err != nil {
				t.Fatalf("native.Inbox: %v", err)
			}
			if len(wantInbox) != 0 || len(gotInbox) != 0 {
				t.Fatalf("Inbox = %+v (want %+v), expected empty", gotInbox, wantInbox)
			}
			assertNoOtherRecipientRowsLoaded(t, "Inbox", storage.messageSearches, tc.allowedRoutes)

			wantTotal, wantUnread, err := ref.Count(tc.recipient)
			if err != nil {
				t.Fatalf("ref.Count: %v", err)
			}
			storage.resetMessageSearches()
			gotTotal, gotUnread, err := gotProvider.Count(tc.recipient)
			if err != nil {
				t.Fatalf("native.Count: %v", err)
			}
			if gotTotal != wantTotal || gotUnread != wantUnread || gotTotal != 0 || gotUnread != 0 {
				t.Fatalf("Count = (%d,%d), want (0,0)", gotTotal, gotUnread)
			}
			assertNoOtherRecipientRowsLoaded(t, "Count", storage.messageSearches, tc.allowedRoutes)

			wantCheck, err := ref.Check(tc.recipient)
			if err != nil {
				t.Fatalf("ref.Check: %v", err)
			}
			storage.resetMessageSearches()
			gotCheck, err := gotProvider.Check(tc.recipient)
			if err != nil {
				t.Fatalf("native.Check: %v", err)
			}
			if len(wantCheck) != 0 || len(gotCheck) != 0 {
				t.Fatalf("Check = %+v (want %+v), expected empty", gotCheck, wantCheck)
			}
			assertNoOtherRecipientRowsLoaded(t, "Check", storage.messageSearches, tc.allowedRoutes)

			storage.resetMessageSearches()
			gotBatchCheck, err := gotProvider.CheckRecipients([]string{tc.recipient})
			if err != nil {
				t.Fatalf("native.CheckRecipients: %v", err)
			}
			if len(gotBatchCheck) != 0 {
				t.Fatalf("CheckRecipients = %+v, expected empty", gotBatchCheck)
			}
			assertNoOtherRecipientRowsLoaded(t, "CheckRecipients", storage.messageSearches, tc.allowedRoutes)
		})
	}

	t.Run("empty recipient slice skips store query", func(t *testing.T) {
		storage.resetMessageSearches()
		got, err := gotProvider.CheckRecipients(nil)
		if err != nil {
			t.Fatalf("native.CheckRecipients(nil): %v", err)
		}
		if len(got) != 0 {
			t.Fatalf("CheckRecipients(nil) = %+v, expected empty", got)
		}
		if len(storage.messageSearches) != 0 {
			t.Fatalf("CheckRecipients(nil) made %d message searches, want 0", len(storage.messageSearches))
		}
	})
}

type twoTableNativeMailStorage struct {
	beads.NativeStorage
	durable   []*beadslib.Issue
	wisps     []*beadslib.Issue
	closedIDs []string
}

func (s *twoTableNativeMailStorage) Close() error { return nil }

func (s *twoTableNativeMailStorage) GetIssue(_ context.Context, id string) (*beadslib.Issue, error) {
	for _, iss := range s.wisps {
		if iss.ID == id {
			return cloneRecordedIssue(iss), nil
		}
	}
	for _, iss := range s.durable {
		if iss.ID == id {
			return cloneRecordedIssue(iss), nil
		}
	}
	return nil, errors.New("not found: issue " + id)
}

func (s *twoTableNativeMailStorage) CloseIssue(_ context.Context, id, _, _, _ string) error {
	s.closedIDs = append(s.closedIDs, id)
	for _, iss := range s.wisps {
		if iss.ID == id {
			iss.Status = beadslib.StatusClosed
			return nil
		}
	}
	for _, iss := range s.durable {
		if iss.ID == id {
			iss.Status = beadslib.StatusClosed
			return nil
		}
	}
	return errors.New("not found: issue " + id)
}

func (s *twoTableNativeMailStorage) SearchIssues(_ context.Context, _ string, filter beadslib.IssueFilter) ([]*beadslib.Issue, error) {
	match := func(rows []*beadslib.Issue) []*beadslib.Issue {
		var out []*beadslib.Issue
		for _, iss := range rows {
			if issueMatchesNativeFilter(iss, filter) {
				out = append(out, cloneRecordedIssue(iss))
			}
		}
		return out
	}
	durable := match(s.durable)
	if filter.SkipWisps {
		return durable, nil
	}
	wisps := match(s.wisps)
	byID := make(map[string]*beadslib.Issue, len(durable)+len(wisps))
	order := make([]string, 0, len(durable)+len(wisps))
	for _, iss := range durable {
		byID[iss.ID] = iss
		order = append(order, iss.ID)
	}
	for _, iss := range wisps {
		if _, seen := byID[iss.ID]; !seen {
			order = append(order, iss.ID)
		}
		byID[iss.ID] = iss
	}
	out := make([]*beadslib.Issue, 0, len(order))
	for _, id := range order {
		out = append(out, byID[id])
	}
	return out, nil
}

func TestArchiveMatchingExcludesShadowedDurableCollision(t *testing.T) {
	base := time.Date(2026, 7, 2, 12, 0, 0, 0, time.UTC)
	storage := &twoTableNativeMailStorage{
		durable: []*beadslib.Issue{{
			ID:        "msg-collision",
			Title:     "Notice",
			Status:    beadslib.StatusOpen,
			IssueType: beadslib.IssueType(messageBeadType),
			Assignee:  "human",
			Sender:    "sender",
			Priority:  2,
			CreatedAt: base,
			Ephemeral: false,
		}},
		wisps: []*beadslib.Issue{
			{
				ID:        "msg-collision",
				Title:     "Handoff",
				Status:    beadslib.StatusOpen,
				IssueType: beadslib.IssueType(messageBeadType),
				Assignee:  "other-recipient",
				Sender:    "sender",
				Priority:  2,
				CreatedAt: base.Add(time.Minute),
				Ephemeral: true,
			},
			{
				ID:        "msg-third",
				Title:     "Unrelated",
				Status:    beadslib.StatusOpen,
				IssueType: beadslib.IssueType(messageBeadType),
				Assignee:  "third-recipient",
				Sender:    "sender",
				Priority:  2,
				CreatedAt: base.Add(2 * time.Minute),
				Ephemeral: true,
			},
		},
	}
	provider := New(beads.NewNativeDoltStoreWithStorage(storage, "test"))

	archived, results, err := provider.ArchiveMatching(ArchiveFilter{
		Recipients:    []string{"human"},
		SubjectPrefix: "Notice",
	})
	if err != nil {
		t.Fatalf("ArchiveMatching: %v", err)
	}
	if len(archived) != 0 || len(results) != 0 || len(storage.closedIDs) != 0 {
		t.Fatalf("ArchiveMatching archived=%+v results=%+v closedIDs=%v, want none", archived, results, storage.closedIDs)
	}

	otherInbox, err := provider.Inbox("other-recipient")
	if err != nil {
		t.Fatalf("Inbox(other-recipient): %v", err)
	}
	if len(otherInbox) != 1 || otherInbox[0].ID != "msg-collision" || otherInbox[0].Subject != "Handoff" {
		t.Fatalf("Inbox(other-recipient) = %+v, want intact canonical wisp Handoff", otherInbox)
	}

	revNotice, err := provider.ArchiveCandidates(ArchiveFilter{
		Recipients:    []string{"other-recipient", "human"},
		SubjectPrefix: "Notice",
	})
	if err != nil {
		t.Fatalf("ArchiveCandidates(reversed Notice): %v", err)
	}
	if len(revNotice) != 0 {
		t.Fatalf("ArchiveCandidates(reversed Notice) = %+v, want empty", revNotice)
	}

	revHandoff, err := provider.ArchiveCandidates(ArchiveFilter{
		Recipients:    []string{"other-recipient", "human"},
		SubjectPrefix: "Handoff",
	})
	if err != nil {
		t.Fatalf("ArchiveCandidates(reversed Handoff): %v", err)
	}
	if len(revHandoff) != 1 || revHandoff[0].ID != "msg-collision" || revHandoff[0].To != "other-recipient" {
		t.Fatalf("ArchiveCandidates(reversed Handoff) = %+v, want canonical wisp for other-recipient", revHandoff)
	}
}

// replyingNativeMailStorage also stores the messages it is given.
type replyingNativeMailStorage struct {
	recordingNativeMailStorage
}

func (s *replyingNativeMailStorage) CreateIssue(_ context.Context, issue *beadslib.Issue, _ string) error {
	issue.ID = fmt.Sprintf("msg-reply-%d", len(s.issues))
	s.issues = append(s.issues, cloneRecordedIssue(issue))
	return nil
}

// Mail that a bd-backed store wrote can name its sender in the metadata alone. A
// city that changes to the native store must still show it, find it by its
// sender and answer it, all without writing to the stored message.
func TestNativeStoreMailWithSenderInMetadataOnly(t *testing.T) {
	storage := &replyingNativeMailStorage{}
	for _, m := range []beads.Bead{
		{ID: "msg-metadata", Metadata: map[string]string{"from": "alice"}},
		{ID: "msg-both", From: "bob", Metadata: map[string]string{"from": "alice"}},
		{ID: "msg-column", From: "alice"},
	} {
		m.Title, m.Type, m.Assignee, m.Ephemeral = m.ID, messageBeadType, "worker", true
		m.CreatedAt = time.Date(2026, 7, 2, 12, 0, 0, 0, time.UTC)
		if err := storage.addBead(m); err != nil {
			t.Fatal(err)
		}
	}
	stored := make([]*beadslib.Issue, 0, len(storage.issues))
	for _, row := range storage.issues {
		stored = append(stored, cloneRecordedIssue(row))
	}
	provider := New(beads.NewNativeDoltStoreWithStorage(storage, "test"))
	want := map[string]string{"msg-metadata": "alice", "msg-both": "bob", "msg-column": "alice"}
	senders := func(messages []mail.Message) map[string]string {
		got := make(map[string]string, len(messages))
		for _, m := range messages {
			got[m.ID] = m.From
		}
		return got
	}

	inbox, err := provider.Inbox("worker")
	if err != nil {
		t.Fatalf("Inbox: %v", err)
	}
	if got := senders(inbox); !reflect.DeepEqual(got, want) {
		t.Errorf("Inbox senders = %v, want %v", got, want)
	}
	for id, sender := range want {
		got, err := provider.Get(id)
		if err != nil {
			t.Fatalf("Get(%s): %v", id, err)
		}
		if got.From != sender {
			t.Errorf("Get(%s) sender = %q, want %q", id, got.From, sender)
		}
	}

	archivable, err := provider.ArchiveCandidates(ArchiveFilter{From: "alice"})
	if err != nil {
		t.Fatalf("ArchiveCandidates: %v", err)
	}
	fromAlice := map[string]string{"msg-metadata": "alice", "msg-column": "alice"}
	if got := senders(archivable); !reflect.DeepEqual(got, fromAlice) {
		t.Errorf("ArchiveCandidates from alice = %v, want %v", got, fromAlice)
	}

	for id, sender := range want {
		reply, err := provider.Reply(id, "worker", "", "answer")
		if err != nil {
			t.Errorf("Reply(%s): %v", id, err)
			continue
		}
		if reply.To != sender {
			t.Errorf("Reply(%s) goes to %q, want %q", id, reply.To, sender)
		}
	}
	if got := storage.issues[:len(stored)]; !reflect.DeepEqual(got, stored) {
		t.Errorf("the stored messages changed:\ngot:  %+v\nwant: %+v", got, stored)
	}
}
