package extmsg

import (
	"fmt"
	"slices"
	"sync"

	"github.com/gastownhall/gascity/internal/beads"
)

// inboundRoutes is an admission snapshot, never authority to send. The live
// membership and session checks still run before every fan-out.
type inboundRoutes struct {
	mu        sync.RWMutex
	members   map[ConversationRef]map[string]string
	addresses map[string]string
}

func (r *inboundRoutes) set(ref ConversationRef, selector, id string) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	ref = normalizeConversationRef(ref)
	if r.members == nil {
		r.members = make(map[ConversationRef]map[string]string)
	}
	if r.members[ref] == nil {
		r.members[ref] = make(map[string]string)
	}
	if id == "" {
		// A membership repair need not resolve the session a second time.
		if r.members[ref][selector] != "" {
			return
		}
		id = r.addresses[selector]
	}
	r.members[ref][selector] = id
}

func (r *inboundRoutes) remove(ref ConversationRef, selector string) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	ref = normalizeConversationRef(ref)
	delete(r.members[ref], selector)
	if len(r.members[ref]) == 0 {
		delete(r.members, ref)
	}
}

// PrimeInboundRoutes seeds the local projection when a city's services open.
// It runs before publishing the services, never from POST or a receipt read.
func (s *Services) PrimeInboundRoutes(defaults bool) error {
	b, ok := s.Bindings.(*bindingService)
	if !ok || b.routes == nil {
		return nil
	}
	rows, err := b.store.List(beads.ListQuery{Label: labelMembershipBase})
	if err != nil {
		return fmt.Errorf("load inbound memberships: %w", err)
	}
	if len(rows) == 0 && !defaults {
		return nil
	}
	infos, err := b.sessions.ListAddresses(false)
	if err != nil {
		return fmt.Errorf("load inbound addresses: %w", err)
	}
	addresses := make(map[string]string)
	for _, info := range infos {
		for _, name := range []string{info.ID, info.SessionName, info.Alias, info.Template} {
			if name == "" {
				continue
			}
			if old, found := addresses[name]; found && old != info.ID {
				addresses[name] = ""
			} else {
				addresses[name] = info.ID
			}
		}
	}
	b.routes.addresses = addresses
	for _, row := range rows {
		if row.Status == "closed" {
			continue
		}
		m, err := decodeMembershipBead(row)
		if err != nil {
			return fmt.Errorf("decode inbound membership: %w", err)
		}
		b.routes.set(m.Conversation, m.SessionID, addresses[m.SessionID])
	}
	return nil
}

// InboundSessionIDs returns only known concrete destinations, without
// probing a store. A cold named session acquires its id at materialization.
func (s Services) InboundSessionIDs(ref ConversationRef, defaultAgent string) []string {
	b, ok := s.Bindings.(*bindingService)
	if !ok || b.routes == nil {
		return nil
	}
	r := b.routes
	r.mu.RLock()
	defer r.mu.RUnlock()
	members := r.members[normalizeConversationRef(ref)]
	var ids []string
	for _, id := range members {
		if id != "" {
			ids = append(ids, id)
		}
	}
	if len(members) == 0 && r.addresses[defaultAgent] != "" {
		ids = append(ids, r.addresses[defaultAgent])
	}
	slices.Sort(ids)
	return slices.Compact(ids)
}

// ObserveInboundSession records a session materialized by the live resolver.
func (s Services) ObserveInboundSession(ref ConversationRef, selector, id string) {
	b, ok := s.Bindings.(*bindingService)
	if !ok || b.routes == nil {
		return
	}
	r := b.routes
	r.mu.Lock()
	defer r.mu.Unlock()
	members := r.members[normalizeConversationRef(ref)]
	if _, present := members[selector]; present {
		members[selector] = id
	}
}
