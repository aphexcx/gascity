package main

import (
	"context"
	"reflect"
	"strings"
	"testing"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/runtime"
	sessionpkg "github.com/gastownhall/gascity/internal/session"
)

func configDriftAliasTestIntPtr(v int) *int {
	return &v
}

// TestReconcileSessionBeads_ConfigDriftDeferredOnPoolAliasAssignedWork pins
// gf-0bqm: a canonical singleton pool lane (max_active_sessions=1) whose
// `gc hook --claim` stamped its ticket assignee in pool-alias form
// (assignee == template/alias, not session_id/session_name) must defer
// config-drift drain while that work is open or in_progress, then drain once
// the work closes.
func TestReconcileSessionBeads_ConfigDriftDeferredOnPoolAliasAssignedWork(t *testing.T) {
	const (
		rigName     = "gascity"
		agentName   = "implementation-worker-opus"
		template    = rigName + "/" + agentName
		sessionName = agentName + "-gc-lane-1"
	)

	env := newReconcilerTestEnv()
	rigStore := beads.NewMemStore()
	env.cfg = &config.City{
		Rigs: []config.Rig{{Name: rigName, Path: "/tmp/rig-" + rigName}},
		Agents: []config.Agent{{
			Dir:               rigName,
			Name:              agentName,
			MaxActiveSessions: configDriftAliasTestIntPtr(1),
		}},
	}

	oldRuntime := runtime.Config{Command: "old-cmd"}
	newTP := TemplateParams{
		Command:      "new-cmd",
		SessionName:  sessionName,
		TemplateName: template,
		Alias:        template,
	}
	env.desiredState[sessionName] = newTP
	if err := env.sp.Start(context.Background(), sessionName, oldRuntime); err != nil {
		t.Fatalf("Start(old runtime): %v", err)
	}

	session := env.createSessionBead(sessionName, template)
	env.markSessionActive(&session)
	env.setSessionMetadata(&session, map[string]string{
		"alias":                template,
		"agent_name":           template,
		poolManagedMetadataKey: boolMetadata(true),
		"session_origin":       "ephemeral",
		"started_config_hash":  runtime.CoreFingerprint(oldRuntime),
		"started_live_hash":    runtime.LiveFingerprint(oldRuntime),
	})

	work, err := rigStore.Create(beads.Bead{
		Title:    "in-flight alias-form ticket",
		Type:     "task",
		Status:   "open",
		Assignee: template,
	})
	if err != nil {
		t.Fatalf("rigStore.Create(work): %v", err)
	}
	inProgress := "in_progress"
	if err := rigStore.Update(work.ID, beads.UpdateOpts{Status: &inProgress}); err != nil {
		t.Fatalf("rigStore.Update(in_progress): %v", err)
	}

	reconcileWithRig := func() {
		cfgNames := configuredSessionNames(env.cfg, "", env.store)
		reconcileSessionBeadsAtPath(
			context.Background(),
			"",
			[]beads.Bead{session},
			env.desiredState,
			cfgNames,
			env.cfg,
			env.sp,
			env.store,
			nil,
			nil,
			map[string]beads.Store{rigName: rigStore},
			nil,
			env.dt,
			map[string]int{template: 1},
			false,
			nil,
			"",
			nil,
			env.clk,
			env.rec,
			0,
			0,
			&env.stdout,
			&env.stderr,
			env.startOptions...,
		)
	}

	// Tick 1: work is in_progress under pool alias -> config-drift drain must be deferred.
	reconcileWithRig()
	if ds := env.dt.get(session.ID); ds != nil {
		t.Fatalf("expected config-drift drain to be deferred for pool-alias live assigned work, got drain=%+v stdout=%q stderr=%q",
			ds, env.stdout.String(), env.stderr.String())
	}
	if !env.sp.IsRunning(sessionName) {
		t.Fatalf("session %q was stopped despite pool-alias live assigned work", sessionName)
	}
	if !strings.Contains(env.stdout.String(), "Skipping config-drift drain for '"+sessionName+"': live assigned work found") {
		t.Fatalf("stdout = %q, want config-drift live assigned work deferral log", env.stdout.String())
	}

	// Tick 2: work closes -> config-drift drain must now begin.
	if err := rigStore.Close(work.ID); err != nil {
		t.Fatalf("rigStore.Close(work): %v", err)
	}
	env.stdout.Reset()
	reconcileWithRig()
	ds := env.dt.get(session.ID)
	if ds == nil || ds.reason != "config-drift" {
		t.Fatalf("after pool-alias work closed, drain = %+v, want reason=config-drift (stdout=%q stderr=%q)",
			ds, env.stdout.String(), env.stderr.String())
	}
}

// TestReconcileSessionBeads_ConfigDriftDeferredOnNamepoolAliasAssignedWork
// verifies that a namepool pool member (stable polecat alias such as "nux")
// defers config-drift drain while holding assigned work under its alias.
func TestReconcileSessionBeads_ConfigDriftDeferredOnNamepoolAliasAssignedWork(t *testing.T) {
	const (
		template    = "polecat"
		alias       = "nux"
		sessionName = "polecat-gc-nux"
	)

	env := newReconcilerTestEnv()
	env.cfg = &config.City{
		Agents: []config.Agent{{
			Name:          template,
			NamepoolNames: []string{"nux", "furiosa"},
		}},
	}
	oldRuntime := runtime.Config{Command: "old-cmd"}
	env.desiredState[sessionName] = TemplateParams{
		Command:      "new-cmd",
		SessionName:  sessionName,
		TemplateName: template,
		Alias:        alias,
	}
	if err := env.sp.Start(context.Background(), sessionName, oldRuntime); err != nil {
		t.Fatalf("Start(old runtime): %v", err)
	}

	session := env.createSessionBead(sessionName, template)
	env.markSessionActive(&session)
	env.setSessionMetadata(&session, map[string]string{
		"alias":                alias,
		poolManagedMetadataKey: boolMetadata(true),
		"pool_slot":            "1",
		"session_origin":       "ephemeral",
		"started_config_hash":  runtime.CoreFingerprint(oldRuntime),
		"started_live_hash":    runtime.LiveFingerprint(oldRuntime),
	})

	mustCreateInProgressWork(t, env.store, alias)

	env.reconcile([]beads.Bead{session})
	if ds := env.dt.get(session.ID); ds != nil {
		t.Fatalf("expected config-drift drain to be deferred for namepool alias %q, got drain=%+v", alias, ds)
	}
}

// TestReconcileSessionBeads_ConfigDriftDeferredOnManualAliasAssignedWork
// verifies that an explicitly aliased manual session (e.g.
// `gc session new lane --alias lane1` on an unconstrained template) defers
// config-drift drain while holding work assigned to its alias, then drains once
// that work closes.
func TestReconcileSessionBeads_ConfigDriftDeferredOnManualAliasAssignedWork(t *testing.T) {
	const (
		template    = "lane"
		alias       = "lane1"
		sessionName = "s-gc-7"
	)

	env := newReconcilerTestEnv()
	env.cfg = &config.City{
		Agents: []config.Agent{{Name: template}}, // MaxActiveSessions == nil
	}
	oldRuntime := runtime.Config{Command: "old-cmd"}
	env.desiredState[sessionName] = TemplateParams{
		Command:       "new-cmd",
		SessionName:   sessionName,
		TemplateName:  template,
		Alias:         alias,
		ManualSession: true,
	}
	if err := env.sp.Start(context.Background(), sessionName, oldRuntime); err != nil {
		t.Fatalf("Start(old runtime): %v", err)
	}

	session := env.createSessionBead(sessionName, template)
	env.markSessionActive(&session)
	env.setSessionMetadata(&session, map[string]string{
		"alias":               alias,
		"session_origin":      "manual",
		"started_config_hash": runtime.CoreFingerprint(oldRuntime),
		"started_live_hash":   runtime.LiveFingerprint(oldRuntime),
	})

	work := mustCreateInProgressWork(t, env.store, alias)

	env.reconcile([]beads.Bead{session})
	if ds := env.dt.get(session.ID); ds != nil {
		t.Fatalf("expected config-drift drain to be deferred for manual alias %q, got drain=%+v", alias, ds)
	}

	if err := env.store.Close(work.ID); err != nil {
		t.Fatalf("Close(work): %v", err)
	}
	env.reconcile([]beads.Bead{session})
	ds := env.dt.get(session.ID)
	if ds == nil || ds.reason != "config-drift" {
		t.Fatalf("after manual-alias work closed, drain = %+v, want reason=config-drift", ds)
	}
}

// TestReconcileSessionBeads_ConfigDriftDeferredOnAliasHistoryAssignedWork
// verifies that work claimed under a prior stable alias preserved in
// alias_history also defers config-drift drain.
func TestReconcileSessionBeads_ConfigDriftDeferredOnAliasHistoryAssignedWork(t *testing.T) {
	const (
		template    = "lane"
		sessionName = "lane-gc-1"
	)

	env := newReconcilerTestEnv()
	env.cfg = &config.City{
		Agents: []config.Agent{{
			Name:              template,
			MaxActiveSessions: configDriftAliasTestIntPtr(1),
		}},
	}
	oldRuntime := runtime.Config{Command: "old-cmd"}
	env.desiredState[sessionName] = TemplateParams{
		Command:      "new-cmd",
		SessionName:  sessionName,
		TemplateName: template,
		Alias:        template,
	}
	if err := env.sp.Start(context.Background(), sessionName, oldRuntime); err != nil {
		t.Fatalf("Start(old runtime): %v", err)
	}

	session := env.createSessionBead(sessionName, template)
	env.markSessionActive(&session)
	env.setSessionMetadata(&session, map[string]string{
		"alias":                template,
		"alias_history":        "lane-prev",
		poolManagedMetadataKey: boolMetadata(true),
		"session_origin":       "ephemeral",
		"started_config_hash":  runtime.CoreFingerprint(oldRuntime),
		"started_live_hash":    runtime.LiveFingerprint(oldRuntime),
	})

	mustCreateInProgressWork(t, env.store, "lane-prev")

	env.reconcile([]beads.Bead{session})
	if ds := env.dt.get(session.ID); ds != nil {
		t.Fatalf("expected config-drift drain to be deferred for alias_history claim, got drain=%+v", ds)
	}
}

// TestReconcileSessionBeads_ConfigDriftIgnoresTransientPoolSlotAlias is the
// negative pin matching TestAssignmentGuardsIgnoreTransientPoolSlotAliases:
// a transient numeric pool slot alias (rebinding chair name on a multi-slot
// non-namepool pool, or stale numbered "-N" suffix on a canonical singleton
// pool) must NOT shield a drifted session from config-drift drain.
func TestReconcileSessionBeads_ConfigDriftIgnoresTransientPoolSlotAlias(t *testing.T) {
	t.Run("multi-slot pool ignores legacy slot alias and history", func(t *testing.T) {
		const (
			template    = "worker"
			sessionName = "worker-gc-slot-1"
		)
		env := newReconcilerTestEnv()
		env.cfg = &config.City{
			Agents: []config.Agent{{Name: template}}, // MaxActiveSessions == nil -> transient pool slots
		}
		oldRuntime := runtime.Config{Command: "old-cmd"}
		env.desiredState[sessionName] = TemplateParams{
			Command:      "new-cmd",
			SessionName:  sessionName,
			TemplateName: template,
		}
		if err := env.sp.Start(context.Background(), sessionName, oldRuntime); err != nil {
			t.Fatalf("Start(old runtime): %v", err)
		}

		session := env.createSessionBead(sessionName, template)
		env.markSessionActive(&session)
		env.setSessionMetadata(&session, map[string]string{
			"alias":                "worker-1",
			"alias_history":        "worker-0",
			poolManagedMetadataKey: boolMetadata(true),
			"pool_slot":            "1",
			"session_origin":       "ephemeral",
			"started_config_hash":  runtime.CoreFingerprint(oldRuntime),
			"started_live_hash":    runtime.LiveFingerprint(oldRuntime),
		})

		mustCreateInProgressWork(t, env.store, "worker-1")
		mustCreateInProgressWork(t, env.store, "worker-0")

		env.reconcile([]beads.Bead{session})
		ds := env.dt.get(session.ID)
		if ds == nil || ds.reason != "config-drift" {
			t.Fatalf("transient pool slot alias shielded config-drift drain: drain=%+v, want reason=config-drift", ds)
		}
	})

	t.Run("canonical singleton pool ignores stale numbered slot alias", func(t *testing.T) {
		const (
			template    = "worker"
			sessionName = "worker-gc-singleton-1"
		)
		env := newReconcilerTestEnv()
		env.cfg = &config.City{
			Agents: []config.Agent{{
				Name:              template,
				MaxActiveSessions: configDriftAliasTestIntPtr(1),
			}},
		}
		oldRuntime := runtime.Config{Command: "old-cmd"}
		env.desiredState[sessionName] = TemplateParams{
			Command:      "new-cmd",
			SessionName:  sessionName,
			TemplateName: template,
			Alias:        template,
		}
		if err := env.sp.Start(context.Background(), sessionName, oldRuntime); err != nil {
			t.Fatalf("Start(old runtime): %v", err)
		}

		session := env.createSessionBead(sessionName, template)
		env.markSessionActive(&session)
		env.setSessionMetadata(&session, map[string]string{
			"alias":                "worker",
			"alias_history":        "worker-1",
			poolManagedMetadataKey: boolMetadata(true),
			"session_origin":       "ephemeral",
			"started_config_hash":  runtime.CoreFingerprint(oldRuntime),
			"started_live_hash":    runtime.LiveFingerprint(oldRuntime),
		})

		mustCreateInProgressWork(t, env.store, "worker-1")

		env.reconcile([]beads.Bead{session})
		ds := env.dt.get(session.ID)
		if ds == nil || ds.reason != "config-drift" {
			t.Fatalf("stale numbered slot alias shielded singleton config-drift drain: drain=%+v, want reason=config-drift", ds)
		}
	})

	t.Run("multi-slot pool still defers on session ID claim", func(t *testing.T) {
		const (
			template    = "worker"
			sessionName = "worker-gc-slot-2"
		)
		env := newReconcilerTestEnv()
		env.cfg = &config.City{
			Agents: []config.Agent{{Name: template}},
		}
		oldRuntime := runtime.Config{Command: "old-cmd"}
		env.desiredState[sessionName] = TemplateParams{
			Command:      "new-cmd",
			SessionName:  sessionName,
			TemplateName: template,
		}
		if err := env.sp.Start(context.Background(), sessionName, oldRuntime); err != nil {
			t.Fatalf("Start(old runtime): %v", err)
		}

		session := env.createSessionBead(sessionName, template)
		env.markSessionActive(&session)
		env.setSessionMetadata(&session, map[string]string{
			poolManagedMetadataKey: boolMetadata(true),
			"pool_slot":            "1",
			"session_origin":       "ephemeral",
			"started_config_hash":  runtime.CoreFingerprint(oldRuntime),
			"started_live_hash":    runtime.LiveFingerprint(oldRuntime),
		})

		mustCreateInProgressWork(t, env.store, session.ID)

		env.reconcile([]beads.Bead{session})
		if ds := env.dt.get(session.ID); ds != nil {
			t.Fatalf("multi-slot pool claim under session.ID should defer config-drift, got drain=%+v", ds)
		}
	})
}

func TestSessionConfigDriftAssignmentIdentifiers(t *testing.T) {
	tests := []struct {
		name string
		cfg  *config.City
		info sessionpkg.Info
		want []string
	}{
		{
			name: "canonical singleton pool includes alias even when template name ends in hyphen-digit",
			cfg: &config.City{
				Agents: []config.Agent{{
					Dir:               "houmanoids-www",
					Name:              "implementation-worker-codex-www-3",
					MaxActiveSessions: configDriftAliasTestIntPtr(1),
				}},
			},
			info: sessionpkg.Info{
				ID:                  "ci-wisp-pijz33l",
				SessionNameMetadata: "implementation-worker-codex-www-3-ci-wisp-pijz33l",
				Template:            "houmanoids-www/implementation-worker-codex-www-3",
				Alias:               "houmanoids-www/implementation-worker-codex-www-3",
				PoolManaged:         true,
				SessionOrigin:       "ephemeral",
			},
			want: []string{
				"ci-wisp-pijz33l",
				"implementation-worker-codex-www-3-ci-wisp-pijz33l",
				"houmanoids-www/implementation-worker-codex-www-3",
			},
		},
		{
			name: "canonical singleton pool excludes stale numbered slot alias",
			cfg: &config.City{
				Agents: []config.Agent{{
					Dir:               "gascity",
					Name:              "worker",
					MaxActiveSessions: configDriftAliasTestIntPtr(1),
				}},
			},
			info: sessionpkg.Info{
				ID:                  "s-1",
				SessionNameMetadata: "worker-s-1",
				Template:            "gascity/worker",
				Alias:               "gascity/worker",
				AliasHistory:        []string{"gascity/worker-1", "gascity/old-lane"},
				PoolManaged:         true,
				SessionOrigin:       "ephemeral",
			},
			want: []string{"s-1", "worker-s-1", "gascity/worker", "gascity/old-lane"},
		},
		{
			name: "namepool member includes alias and history despite pool_slot",
			cfg: &config.City{
				Agents: []config.Agent{{
					Name:          "polecat",
					NamepoolNames: []string{"nux", "furiosa"},
				}},
			},
			info: sessionpkg.Info{
				ID:                  "s-2",
				SessionNameMetadata: "polecat-s-2",
				Template:            "polecat",
				Alias:               "nux",
				AliasHistory:        []string{"furiosa"},
				PoolManaged:         true,
				PoolSlot:            "1",
				SessionOrigin:       "ephemeral",
			},
			want: []string{"s-2", "polecat-s-2", "nux", "furiosa"},
		},
		{
			name: "manual session on multi-slot template includes alias",
			cfg: &config.City{
				Agents: []config.Agent{{Name: "lane"}},
			},
			info: sessionpkg.Info{
				ID:                  "gc-7",
				SessionNameMetadata: "s-gc-7",
				Template:            "lane",
				Alias:               "lane1",
				SessionOrigin:       "manual",
			},
			want: []string{"gc-7", "s-gc-7", "lane1"},
		},
		{
			name: "legacy manual session without pool markers includes alias",
			cfg: &config.City{
				Agents: []config.Agent{{Name: "lane"}},
			},
			info: sessionpkg.Info{
				ID:                  "gc-8",
				SessionNameMetadata: "s-gc-8",
				Template:            "lane",
				Alias:               "lane2",
				SessionOrigin:       "ephemeral",
			},
			want: []string{"gc-8", "s-gc-8", "lane2"},
		},
		{
			name: "multi-slot transient pool excludes alias and history",
			cfg: &config.City{
				Agents: []config.Agent{{Name: "worker"}},
			},
			info: sessionpkg.Info{
				ID:                  "s-3",
				SessionNameMetadata: "worker-s-3",
				Template:            "worker",
				Alias:               "worker-1",
				AliasHistory:        []string{"worker-0"},
				PoolManaged:         true,
				PoolSlot:            "1",
				SessionOrigin:       "ephemeral",
			},
			want: []string{"s-3", "worker-s-3"},
		},
		{
			name: "pool-managed session with nil config stays on narrow set",
			cfg:  nil,
			info: sessionpkg.Info{
				ID:                  "s-4",
				SessionNameMetadata: "worker-s-4",
				Template:            "worker",
				Alias:               "worker-1",
				PoolManaged:         true,
				PoolSlot:            "1",
				SessionOrigin:       "ephemeral",
			},
			want: []string{"s-4", "worker-s-4"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := sessionConfigDriftAssignmentIdentifiers(tc.info, tc.cfg)
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("sessionConfigDriftAssignmentIdentifiers() = %#v, want %#v", got, tc.want)
			}
		})
	}
}
