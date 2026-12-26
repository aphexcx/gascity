package runtime

import (
	"errors"
	"io"
)

// ErrSessionNotOwned reports a verb refused because the session exists but
// carries no record that it belongs to the city the provider acts for.
var ErrSessionNotOwned = errors.New("session does not carry this city's mark")

// ErrCityServedElsewhere reports a claim refused because another gc process
// still serves this same city.
var ErrCityServedElsewhere = errors.New("another gc serves this city")

// UnownedSession is a session on a shared server that is not the asking
// city's own.
type UnownedSession struct {
	Name string
	// CityPath is the city the session belongs to, or empty when the session
	// carries no readable owner.
	CityPath string
}

// CityServerProvider is an optional extension for providers whose sessions
// live on a server that another city can reach under the same name (a tmux
// socket). The name alone never proves whose the server is: ownership is read
// from the sessions and the server themselves, and a city holds a claim on the
// server for as long as it serves it.
type CityServerProvider interface {
	// UnownedSessions lists the sessions on the server that are not this
	// city's: another city's, and those whose owner cannot be read.
	UnownedSessions() ([]UnownedSession, error)
	// ReclaimSession marks a session without a readable owner as this city's
	// when it carries instanceToken, the random value this city recorded when
	// it started the session. It reports whether the session was marked.
	ReclaimSession(name, instanceToken string) (bool, error)
	// CheckCityServer reports, without writing anything, why this city must
	// not start on the server: another city is using it.
	CheckCityServer() error
	// ClaimCityServer takes the server for this city, or returns
	// CheckCityServer's refusal. The claim ends when the closer is closed or
	// the process dies.
	ClaimCityServer() (io.Closer, error)
}
