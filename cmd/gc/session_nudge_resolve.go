package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/runtime"
	"github.com/gastownhall/gascity/internal/session"
)

// runSessionNudge runs one gc session nudge. It loads the city config and
// opens the store once, resolves the target with one read of its session bead,
// and delivers it.
//
// Its session providers are built from what the call already holds, never from
// a listing of every session (newSessionProvider's snapshot, a
// bd list --label=gc:session --limit 0 plus a wisp scan on a bd store, and a
// second config load). The resolve provider is built from the config alone: it
// only reads the live runtime id of a configured named session, whose route
// the config gives. The delivery provider is built from a snapshot of the
// resolved session alone, which routes that session exactly as the full
// snapshot would; the mail-wake path builds its provider the same way.
func runSessionNudge(identifier, message string, mode nudgeDeliveryMode, jsonOutput bool, holdSource, holdKey, mailID string, stdout, stderr io.Writer) int {
	cityPath, err := resolveCity()
	if err != nil {
		fmt.Fprintf(stderr, "gc session nudge: %v\n", err) //nolint:errcheck // best-effort stderr
		return 1
	}
	cfg, err := loadCityConfig(cityPath, stderr)
	if err != nil {
		fmt.Fprintf(stderr, "gc session nudge: %v\n", err) //nolint:errcheck // best-effort stderr
		return 1
	}
	store, err := openNudgeBeadStoreErr(cityPath)
	if err != nil || store.Store == nil {
		fmt.Fprintf(stderr, "gc session nudge: opening the nudge store for %q: %v\n", identifier, err) //nolint:errcheck // best-effort stderr
		return 1
	}
	providerCtx := sessionProviderContextForCity(cfg, cityPath, os.Getenv("GC_SESSION"))
	resolveSP, err := newSessionProviderFromContext(providerCtx, nil)
	if err != nil {
		fmt.Fprintf(stderr, "gc session nudge: constructing session provider: %v\n", err) //nolint:errcheck // best-effort stderr
		return 1
	}
	target, err := resolveSessionNudgeTarget(cityPath, cfg, cliSessionStore(store.Store, cfg, cityPath), identifier, resolveSP)
	if err != nil {
		fmt.Fprintf(stderr, "gc session nudge: %v\n", err) //nolint:errcheck // best-effort stderr
		return 1
	}
	sp, err := newSessionProviderFromContext(providerCtx, newSessionBeadSnapshotFromInfos([]session.Info{*target.resolvedSession}))
	if err != nil {
		fmt.Fprintf(stderr, "gc session nudge: constructing session provider: %v\n", err) //nolint:errcheck // best-effort stderr
		return 1
	}
	target.holdSource, target.holdKey = holdSource, holdKey
	if mailID = strings.TrimSpace(mailID); mailID != "" {
		// Looked up now: an id that cannot be read as a mail would fail every
		// delivery to the session, not only this nudge's.
		mails := newMailProviderWithSessionStore(cliMailStore(store.Store, cfg, cityPath).Store, cliSessionStore(store.Store, cfg, cityPath))
		if _, err := mails.Get(mailID); err != nil {
			fmt.Fprintf(stderr, "gc session nudge: --mail %s: %v\n", mailID, err) //nolint:errcheck // best-effort stderr
			return 1
		}
		target.reference = &nudgeReference{Kind: "mail", ID: mailID}
	}
	return deliverSessionNudgeWithWorker(target, store.Store, sp, message, mode, jsonOutput, stdout, stderr)
}

// resolveSessionNudgeTarget resolves the target of one gc session nudge, reading
// its session bead once, and keeps that record on the target for the rest of
// the call (nudgeTarget.resolvedSession).
func resolveSessionNudgeTarget(cityPath string, cfg *config.City, sessStore beads.Store, identifier string, sp runtime.Provider) (nudgeTarget, error) {
	info, err := resolveSessionNudgeRecord(cityPath, cfg, sessStore, identifier, sp)
	if err != nil {
		if errors.Is(err, session.ErrSessionNotFound) {
			return nudgeTarget{}, fmt.Errorf("%w: %q", session.ErrSessionNotFound, identifier)
		}
		return nudgeTarget{}, err
	}
	target := resolveNudgeTargetFromSessionInfo(cityPath, cfg, info)
	target.resolvedSession = &info
	return target, nil
}

// resolveSessionNudgeRecord finds the session record an identifier names, in
// the precedence every session resolution uses:
//
//  1. an exact session bead id: one read, which is also the record. It comes
//     first so no configured name spelled like an id (a runtime name may look
//     like one) can redirect a nudge meant for that session;
//  2. a configured named session whose runtime is live: the runtime's
//     GC_SESSION_ID names the bead, read once and accepted only when it is the
//     canonical holder (liveConfiguredNamedSessionRecord);
//  3. anything else: the full resolution of resolveSessionIDWithOptions,
//     materializing a configured named session that has no bead, then one read
//     of the bead it names.
//
// Steps 1 and 2 never scan the store: a running named target costs two reads
// (the exact-id probe and its bead), a session id one. Step 3 keeps every rule
// it had: it is the road of a stopped named session (which the nudge wakes) and
// of an alias of a session that is not a configured named one.
func resolveSessionNudgeRecord(cityPath string, cfg *config.City, sessStore beads.Store, identifier string, sp runtime.Provider) (session.Info, error) {
	if sessStore == nil {
		return session.Info{}, session.ErrSessionNotFound
	}
	if strings.HasPrefix(strings.TrimSpace(identifier), templateTargetPrefix) {
		// A template: target names a template to start fresh, never a session.
		return session.Info{}, session.ErrSessionNotFound
	}
	info, _, err := session.ResolveSessionRecordByExactID(sessStore, identifier)
	if err == nil {
		return info, nil
	}
	if !errors.Is(err, session.ErrSessionNotFound) {
		return session.Info{}, err
	}
	if info, ok, err := liveConfiguredNamedSessionRecord(cityPath, cfg, sessStore, identifier, sp); err != nil {
		return session.Info{}, err
	} else if ok {
		return info, nil
	}
	// No provider is handed on: a configured named session that has no bead is
	// materialized with the provider that road builds for itself, as before.
	sessionID, err := resolveSessionIDWithOptions(cityPath, cfg, sessStore, identifier, namedSessionResolveOptions{
		materialize:    true,
		exactIDChecked: true,
	})
	if err != nil {
		return session.Info{}, err
	}
	return sessionFrontDoor(sessStore).Get(sessionID)
}

// liveConfiguredNamedSessionRecord resolves a configured named session target
// through its live runtime: the city config gives the target's runtime name,
// the runtime's GC_SESSION_ID (the variable the nudge's generation fence reads)
// gives the bead id, and session.CanonicalConfiguredNamedSessionRecord reads
// that one bead and accepts it only as the canonical holder.
//
// ok is false, with no error, whenever that road does not apply: the target
// names no configured named session, or its runtime is gone, unreadable or
// carries no id, or the bead it names is not the canonical holder. The caller
// then takes the full resolution, which reads the store itself and reports its
// own errors.
func liveConfiguredNamedSessionRecord(cityPath string, cfg *config.City, sessStore beads.Store, identifier string, sp runtime.Provider) (session.Info, bool, error) {
	if cfg == nil || sessStore == nil || sp == nil {
		return session.Info{}, false, nil
	}
	cityName := config.EffectiveCityName(cfg, filepath.Base(cityPath))
	spec, ok, err := findNamedSessionSpecForTarget(cfg, cityName, identifier)
	if err != nil || !ok {
		return session.Info{}, false, nil
	}
	liveID, err := sp.GetMeta(spec.SessionName, "GC_SESSION_ID")
	if err != nil {
		return session.Info{}, false, nil
	}
	return session.CanonicalConfiguredNamedSessionRecord(sessStore, spec, liveID)
}
