package main

import (
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/runtime"
	sessionpkg "github.com/gastownhall/gascity/internal/session"
)

// cityServers returns the backends of sp whose sessions live on a server that
// another city can reach by the same name (a tmux socket).
func cityServers(sp runtime.Provider) []runtime.CityServerProvider {
	var servers []runtime.CityServerProvider
	for _, leaf := range stopCleanupProviders(sp) {
		if server, ok := leaf.(runtime.CityServerProvider); ok {
			servers = append(servers, server)
		}
	}
	return servers
}

// configuredCityServers returns the session servers a city's config selects. A
// provider that cannot be built is left for the start to report.
func configuredCityServers(cfg *config.City, cityName, cityPath string) []runtime.CityServerProvider {
	sp, err := buildSessionProviderByName(cfg, effectiveProviderName(cfg.Session.Provider), cfg.Session, cityName, cityPath)
	if err != nil {
		return nil
	}
	return cityServers(sp)
}

// checkCityServers refuses a city whose session server another city is using.
// It writes nothing, so a command asks it before it does anything else for the
// city; the claim then settles the race between two starts.
func checkCityServers(cfg *config.City, cityName, cityPath string) error {
	for _, server := range configuredCityServers(cfg, cityName, cityPath) {
		if err := server.CheckCityServer(); err != nil {
			return err
		}
	}
	return nil
}

// cityServerClaims are the claims a serving city holds on its servers.
type cityServerClaims []io.Closer

// Close releases every claim.
func (c cityServerClaims) Close() error {
	var err error
	for _, claim := range c {
		err = errors.Join(err, claim.Close())
	}
	return err
}

// claimCityServers takes every server for its city, or none.
func claimCityServers(servers []runtime.CityServerProvider) (io.Closer, error) {
	var claims cityServerClaims
	for _, server := range servers {
		claim, err := server.ClaimCityServer()
		if err != nil {
			return nil, errors.Join(err, claims.Close())
		}
		claims = append(claims, claim)
	}
	return claims, nil
}

// reclaimOwnSessions marks the sessions of this city that carry no readable
// owner, proven by the instance token the city recorded when it started them,
// and reports in one line each the sessions it leaves alone: another city's,
// and those nobody can be shown to own.
func reclaimOwnSessions(sessFront *sessionpkg.Store, sp runtime.Provider, dryRun bool, stderr io.Writer) error {
	var foreign, unknown []string
	for _, server := range cityServers(sp) {
		unowned, err := server.UnownedSessions()
		if err != nil {
			return err
		}
		var tokens map[string]string
		for _, s := range unowned {
			if s.CityPath != "" {
				foreign = append(foreign, fmt.Sprintf("%s (%s)", s.Name, s.CityPath))
				continue
			}
			if tokens == nil {
				if tokens, err = openSessionInstanceTokens(sessFront); err != nil {
					return err
				}
			}
			reclaimed := false
			if token := tokens[s.Name]; token != "" && !dryRun {
				if reclaimed, err = server.ReclaimSession(s.Name, token); err != nil {
					return err
				}
			}
			if !reclaimed {
				unknown = append(unknown, s.Name)
			}
		}
	}
	if len(foreign) > 0 {
		fmt.Fprintf(stderr, "adoption barrier: leaving %d session(s) of another city alone: %s\n", len(foreign), strings.Join(foreign, ", ")) //nolint:errcheck // best-effort stderr
	}
	if len(unknown) > 0 {
		fmt.Fprintf(stderr, "adoption barrier: leaving %d session(s) without a readable owner alone: %s\n", len(unknown), strings.Join(unknown, ", ")) //nolint:errcheck // best-effort stderr
	}
	return nil
}

func openSessionInstanceTokens(sessFront *sessionpkg.Store) (map[string]string, error) {
	infos, err := sessFront.ListAll(sessionpkg.ListAllOptions{})
	if err != nil {
		return nil, fmt.Errorf("listing beads: %w", err)
	}
	tokens := make(map[string]string, len(infos))
	for _, info := range infos {
		if !info.Closed && info.SessionNameMetadata != "" {
			tokens[info.SessionNameMetadata] = strings.TrimSpace(info.InstanceToken)
		}
	}
	return tokens, nil
}

// claimServers takes the city's session servers for this runtime. It is held
// until shutdown and moves with a provider swap.
func (cr *CityRuntime) claimServers() error {
	claim, err := claimCityServers(cityServers(cr.sp))
	if err != nil {
		return err
	}
	cr.replaceServerClaim(claim)
	return nil
}

// replaceServerClaim installs next and releases the claim it replaces.
func (cr *CityRuntime) replaceServerClaim(next io.Closer) {
	cr.serverClaimMu.Lock()
	previous := cr.serverClaim
	cr.serverClaim = next
	cr.serverClaimMu.Unlock()
	if previous == nil {
		return
	}
	if err := previous.Close(); err != nil {
		fmt.Fprintf(cr.stderr, "%s: releasing the session server claim: %v\n", cr.logPrefix, err) //nolint:errcheck // best-effort stderr
	}
}

// discard shuts down a runtime that never came to run its city: it lost the
// city to a live controller, or a later step of the start failed. The city's
// sessions belong to that controller or to the next start, so none is stopped.
func (cr *CityRuntime) discard() {
	cr.discarded.Store(true)
	cr.shutdown()
}
