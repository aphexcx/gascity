package main

import (
	"context"
	"errors"
	"sync"
)

// stoppedBeadsProviders holds the cities whose bead provider this process has
// shut down (shutdownBeadsProvider) and not started again
// (startBeadsLifecycle), keyed by normalized city path.
//
// It is the stop latch the provider's recovery paths consult. A reader of the
// city's store that outlives the city's stop finds the managed Dolt server
// gone, and both recovery paths answer that by starting it again: the health
// path's recover op (healthBeadsProviderContext) and the store runner's
// transport retry (bdCommandRunnerWithManagedRetryErrContext). The 30s recover
// cooldown paces recoveries of a running city; it does not stop one of a
// stopped city. Every gc spawner of the provider's recover op runs through one
// of these two paths, and the script's recover op is what runs
// `gc dolt-state recover-managed`. The store runner refuses a latched city's
// bd command before it runs bd at all, since bd serves a proxied scope's read
// by starting its proxy and Dolt child again: there a read that succeeds
// undoes the stop as surely as a recovery does.
//
// The latch is process memory, not a file: it says what this process did to
// the city, and a process that never stopped the city has nothing to refuse.
var stoppedBeadsProviders sync.Map // normalized cityPath → struct{}

// cityRunContexts holds the context of each city's latest run in this process
// (newCityContext), keyed as stoppedBeadsProviders is. That context having
// ended is the order to stop the city.
//
// The order comes before the stop latch by up to the city's whole shutdown
// budget, and the city still reads and writes its store in between: its
// shutdown records why each session stopped. So the order refuses recoveries
// and a config reload's provider start, and nothing else. A store found gone
// after it is not started again, since the stop is about to take it away and
// waits for whoever is starting it.
var cityRunContexts sync.Map // normalized cityPath → context.Context

// errBeadsProviderStopped is the refusal a stopped city's recovery paths and
// its store runner return in place of starting its managed Dolt server, or
// running bd against its store, again.
var errBeadsProviderStopped = errors.New("the city's bead provider was stopped; its store is not read and its managed Dolt is not recovered until the city starts again")

// errBeadsProviderStopping is the refusal the recovery paths return between a
// city's stop order and the stop of its bead provider.
var errBeadsProviderStopping = errors.New("the city was ordered to stop; its managed Dolt is not recovered until the city starts again")

// newCityContext returns the context of a new run of the city, which its
// controller runs under, and the cancel that orders that run to stop. The run
// replaces the city's earlier one, whose cancel then orders nothing here.
func newCityContext(cityPath string) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(context.Background())
	cityRunContexts.Store(normalizePathForCompare(cityPath), ctx)
	return ctx, cancel
}

// forgetCityRun records that this process is starting the city again, before
// the new run has its context: an earlier run's stop order ends here.
func forgetCityRun(cityPath string) {
	cityRunContexts.Delete(normalizePathForCompare(cityPath))
}

// latchBeadsProviderStopped records that this process is stopping the city's
// bead provider.
func latchBeadsProviderStopped(cityPath string) {
	stoppedBeadsProviders.Store(normalizePathForCompare(cityPath), struct{}{})
}

// clearBeadsProviderStopped records that this process is starting the city's
// bead provider again.
func clearBeadsProviderStopped(cityPath string) {
	stoppedBeadsProviders.Delete(normalizePathForCompare(cityPath))
}

// beadsProviderStopped reports whether this process stopped the city's bead
// provider and has not started it since.
func beadsProviderStopped(cityPath string) bool {
	_, stopped := stoppedBeadsProviders.Load(normalizePathForCompare(cityPath))
	return stopped
}

// beadsProviderStopOrdered reports whether this process ordered the city to
// stop and has not started it since. The city's bead provider may still run:
// beadsProviderStopped says whether it was stopped.
func beadsProviderStopOrdered(cityPath string) bool {
	run, ok := cityRunContexts.Load(normalizePathForCompare(cityPath))
	return ok && run.(context.Context).Err() != nil
}

// refuseBeadsProviderRecovery returns the error a recovery path answers with in
// place of starting the city's managed Dolt server, or nil while the city runs.
func refuseBeadsProviderRecovery(cityPath string) error {
	switch {
	case beadsProviderStopped(cityPath):
		return errBeadsProviderStopped
	case beadsProviderStopOrdered(cityPath):
		return errBeadsProviderStopping
	default:
		return nil
	}
}

// isBeadsProviderRecoveryRefusal reports whether err is what
// refuseBeadsProviderRecovery answers.
func isBeadsProviderRecoveryRefusal(err error) bool {
	return errors.Is(err, errBeadsProviderStopped) || errors.Is(err, errBeadsProviderStopping)
}
