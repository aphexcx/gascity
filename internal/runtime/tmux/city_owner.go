package tmux

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/gastownhall/gascity/internal/pathutil"
	"github.com/gastownhall/gascity/internal/runtime"
)

// A tmux socket is reached by name, and two cities can hold the same name by
// accident: the name defaults to the city's, and the city's to its folder's.
// So a provider bound to a city never infers ownership from the socket. Each
// session carries the path of the city that started it, and every listing and
// every verb that acts on a session is answered for this city's sessions only.
const (
	// cityPathEnv is the session variable that names the owning city. Every
	// gc-started session has carried it since before ownership was enforced,
	// so a city recognizes the sessions an older gc started.
	cityPathEnv = "GC_CITY_PATH"
	// ownerCityEnv names the owning city on the sessions whose environment
	// must not carry cityPathEnv (a session that targets a remote city). When
	// present it wins.
	ownerCityEnv = "GC_OWNER_CITY_PATH"
	// serverCityOption is the tmux server option that names the city whose
	// server this is. It outlives the city's sessions and its supervisor.
	serverCityOption = "@gc_city_path"

	// sessionCityFormat expands to a session's recorded city. tmux resolves an
	// unknown format name from the session's environment and then from the
	// server's global one, so a value that equals the global one is not yet
	// the session's own (see recordedCity).
	sessionCityFormat = "#{?" + ownerCityEnv + ",#{" + ownerCityEnv + "},#{" + cityPathEnv + "}}"
	// ownedSessionFormat starts with the name because tmux forbids ':' in one.
	ownedSessionFormat = "#{session_name}:#{pid}:#{session_id}:" + sessionCityFormat + ":" + ownerRowEnd

	// ownerRowEnd closes a row. tmux stops expanding a format after a time
	// limit and prints what it has, so on a loaded host a row can end anywhere;
	// only one that reaches this marker is whole. A listing's rows are read
	// with their line ends (see commandOutput).
	ownerRowEnd = "end"

	// serverMarkTries bounds the tries at a mark whose name tmux lost.
	serverMarkTries = 3
)

// cityOwner tells one city's sessions from everything else on a tmux server.
// A nil *cityOwner is a provider that acts for no city and owns every session.
type cityOwner struct {
	tm   *Tmux
	city string

	mu sync.Mutex
	// sameCity caches path comparisons, which resolve symlinks on disk.
	sameCity map[string]bool
	// globalCities caches, per server process, the city paths that the
	// server's global environment (inherited from whoever started the server)
	// could lend to a session without one.
	globalCities map[string][]string
	// exactCity caches the owner read from the session itself, per server
	// process and session id. An owner never changes during a session's life.
	exactCity map[string]string
	// seenOwn holds when a session was last seen to be this city's.
	seenOwn map[string]time.Time
}

// ownSeenFor is how long a session a listing showed as this city's is read
// without asking again. Verbs that act always ask, and each listing replaces
// what the one before it showed.
const ownSeenFor = 10 * time.Second

func newCityOwner(tm *Tmux, city string) *cityOwner {
	if strings.TrimSpace(city) == "" {
		return nil
	}
	return &cityOwner{
		tm:           tm,
		city:         city,
		sameCity:     make(map[string]bool),
		globalCities: make(map[string][]string),
		exactCity:    make(map[string]string),
		seenOwn:      make(map[string]time.Time),
	}
}

// ownedSession is one session on the server with the city it is recorded for;
// city is empty when the session carries no owner.
type ownedSession struct {
	name string
	city string
}

// notOwnedError is a verb refused on a session that is not this city's.
type notOwnedError struct {
	session, socket string
	// city is the other city's path; empty when no owner could be read.
	city string
	// taken marks a refused start, where the name is in use rather than absent.
	taken bool
}

func (e *notOwnedError) Error() string {
	owner := "carries no readable owner"
	if e.city != "" {
		owner = "belongs to the city at " + e.city
	}
	return fmt.Sprintf("session %q on tmux socket %q %s", e.session, e.socket, owner)
}

// Is makes another city's session read as absent: tmux names are unique on a
// server, so this city has no session by that name. A session without a
// readable owner could still be this city's, so it is refused, never absent.
func (e *notOwnedError) Is(target error) bool {
	return target == runtime.ErrSessionNotOwned || (target == runtime.ErrSessionNotFound && e.city != "" && !e.taken)
}

func (o *cityOwner) isOwn(city string) bool {
	if city == "" {
		return false
	}
	o.mu.Lock()
	same, known := o.sameCity[city]
	o.mu.Unlock()
	if known {
		return same
	}
	same = pathutil.SamePath(city, o.city) || sameFolder(city, o.city)
	o.mu.Lock()
	o.sameCity[city] = same
	o.mu.Unlock()
	return same
}

// sameFolder compares the folders behind two paths. Text cannot: a macOS
// volume ignores case, and one folder can be mounted at two places.
func sameFolder(a, b string) bool {
	infoA, errA := os.Stat(a)
	infoB, errB := os.Stat(b)
	return errA == nil && errB == nil && os.SameFile(infoA, infoB)
}

// exactSessionCity reads the owner from the session's own environment, key by
// key: in a whole environment printed line by line, a multi-line value could
// hold a line that looks like a mark.
func (o *cityOwner) exactSessionCity(ctx context.Context, name string) (string, error) {
	city, err := o.sessionValue(ctx, name, ownerCityEnv)
	if city != "" || err != nil {
		return city, err
	}
	return o.sessionValue(ctx, name, cityPathEnv)
}

// inheritedOrOwn is exactSessionCity for a listed city that the server's
// environment could have lent. It asks for the common key first: a session
// whose own path is the listed one needs no second read.
func (o *cityOwner) inheritedOrOwn(ctx context.Context, name, listed string) (string, error) {
	city, err := o.sessionValue(ctx, name, cityPathEnv)
	if err != nil || city == listed {
		return city, err
	}
	owner, err := o.sessionValue(ctx, name, ownerCityEnv)
	if owner != "" || err != nil {
		return owner, err
	}
	return city, nil
}

// sessionValue reads one variable of the session itself; unset reads as empty.
func (o *cityOwner) sessionValue(ctx context.Context, name, key string) (string, error) {
	value, err := o.tm.environmentValue(ctx, name, key)
	if err != nil && !errors.Is(err, errEnvUnset) {
		return "", err
	}
	return strings.TrimSpace(value), nil
}

// noteListing replaces the memory by the sessions a whole listing showed as
// this city's, each with the time it was last read rather than remembered.
func (o *cityOwner) noteListing(own map[string]time.Time) {
	o.mu.Lock()
	o.seenOwn = own
	o.mu.Unlock()
}

func (o *cityOwner) forget(name string) {
	if o == nil {
		return
	}
	o.mu.Lock()
	delete(o.seenOwn, name)
	o.mu.Unlock()
}

func (o *cityOwner) recentlyOwn(name string) (seen time.Time, recent bool) {
	o.mu.Lock()
	defer o.mu.Unlock()
	seen = o.seenOwn[name]
	return seen, time.Since(seen) < ownSeenFor
}

// markEnv returns env with this city recorded as the owner. env must be the
// caller's own copy.
func (o *cityOwner) markEnv(env map[string]string) map[string]string {
	if o == nil || o.isOwn(strings.TrimSpace(env[cityPathEnv])) {
		return env
	}
	env[ownerCityEnv] = o.city
	return env
}

// recordedCity settles the owner of one listed session. seen is what the
// listing expanded; it is the session's own value unless it is empty or could
// have come from the server's global environment, and only then is the session
// asked itself.
func (o *cityOwner) recordedCity(ctx context.Context, serverPID, sessionID, name, seen string) (string, error) {
	seen = strings.TrimSpace(seen)
	if seen != "" {
		global, err := o.serverGlobalCities(ctx, serverPID)
		if err != nil {
			return "", err
		}
		if !slices.Contains(global, seen) {
			return seen, nil
		}
	}
	key := serverPID + sessionID
	o.mu.Lock()
	city, known := o.exactCity[key]
	o.mu.Unlock()
	if known {
		return city, nil
	}
	var err error
	if seen != "" {
		city, err = o.inheritedOrOwn(ctx, name, seen)
	} else {
		city, err = o.exactSessionCity(ctx, name)
	}
	if err != nil {
		return "", err
	}
	o.mu.Lock()
	o.exactCity[key] = city
	o.mu.Unlock()
	return city, nil
}

func (o *cityOwner) serverGlobalCities(ctx context.Context, serverPID string) ([]string, error) {
	o.mu.Lock()
	cities, known := o.globalCities[serverPID]
	o.mu.Unlock()
	if known {
		return cities, nil
	}
	out, err := o.tm.runCtx(ctx, "show-environment", "-g")
	if err != nil {
		return nil, fmt.Errorf("reading the tmux server's environment: %w", err)
	}
	// A line of a multi-line value may only look like a mark. Taking it for one
	// costs an exact read of the session and nothing else.
	for _, line := range strings.Split(out, "\n") {
		if key, value, ok := strings.Cut(line, "="); ok && (key == ownerCityEnv || key == cityPathEnv) {
			cities = append(cities, strings.TrimSpace(value))
		}
	}
	o.mu.Lock()
	o.globalCities[serverPID] = cities
	o.mu.Unlock()
	return cities, nil
}

// rowCity settles the owner of one listed row from the fields after the row's
// own: server pid, session id, city and ownerRowEnd, joined by sep. A row cut
// short is settled by the session itself.
//
// The reads behind it happen once per session, but all in the first listing,
// so they are bounded by tmux's own timeout and not by the caller's budget for
// one listing: a listing cut off would never get past them.
func (o *cityOwner) rowCity(ctx context.Context, name, recorded, sep string) (string, error) {
	ctx = context.WithoutCancel(ctx)
	if whole, ok := strings.CutSuffix(recorded, sep+ownerRowEnd); ok {
		if fields := strings.SplitN(whole, sep, 3); len(fields) == 3 && strings.HasPrefix(fields[1], "$") {
			return o.recordedCity(ctx, fields[0], fields[1], name, fields[2])
		}
	}
	return o.exactSessionCity(ctx, name)
}

// listedCity is rowCity for a listing, where a row cut short may also be
// settled by what the last listing showed. It also returns when the answer was
// read, for noteListing.
func (o *cityOwner) listedCity(ctx context.Context, name, recorded, sep string) (city string, read time.Time, err error) {
	if !strings.HasSuffix(recorded, sep+ownerRowEnd) {
		if seen, recent := o.recentlyOwn(name); recent {
			return o.city, seen, nil
		}
	}
	city, err = o.rowCity(ctx, name, recorded, sep)
	return city, time.Now(), err
}

// sessions lists every session on the server with its recorded city. A session
// whose name or owner could not be read fails the listing: a partial answer
// would pass one of this city's sessions off as gone.
func (o *cityOwner) sessions(ctx context.Context) ([]ownedSession, error) {
	out, err := o.tm.runCtx(ctx, "list-sessions", "-F", ownedSessionFormat)
	if err != nil {
		return nil, err
	}
	if out == "" {
		o.noteListing(nil)
		return nil, nil
	}
	var found []ownedSession
	own := make(map[string]time.Time)
	for _, line := range strings.Split(strings.TrimSuffix(out, "\n"), "\n") {
		name, recorded, ok := strings.Cut(line, ":")
		if !ok || name == "" {
			return nil, fmt.Errorf("tmux list-sessions: row %q is cut short", line)
		}
		city, read, err := o.listedCity(ctx, name, recorded, ":")
		if errors.Is(err, ErrSessionNotFound) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("reading the owner of session %q: %w", name, err)
		}
		found = append(found, ownedSession{name: name, city: city})
		if o.isOwn(city) {
			own[name] = read
		}
	}
	o.noteListing(own)
	return found, nil
}

// sessionCity asks the live server for the owner of one session. An absent
// session is ErrSessionNotFound or ErrNoServer.
func (o *cityOwner) sessionCity(ctx context.Context, name string) (string, error) {
	out, err := o.tm.runCtx(ctx, "display-message", "-p", "-t", exactPaneTarget(name), ownedSessionFormat)
	if err != nil {
		return "", err
	}
	// Some tmux versions expand the format without a session when the target is
	// missing instead of failing. The exact read then answers for its absence.
	if answered, recorded, ok := strings.Cut(out, ":"); ok && answered == name {
		return o.rowCity(ctx, name, recorded, ":")
	}
	return o.exactSessionCity(ctx, name)
}

// require returns nil when name is this city's session or no session at all
// (the verb itself answers for an absent one), and a *notOwnedError otherwise.
// It asks the server each time: it stands before every verb that acts.
func (o *cityOwner) require(name string) error {
	if o == nil {
		return nil
	}
	city, err := o.sessionCity(context.Background(), name)
	switch {
	case errors.Is(err, ErrSessionNotFound), errors.Is(err, ErrNoServer):
		return nil
	case err != nil:
		return fmt.Errorf("reading the owner of session %q: %w: %w", name, runtime.ErrRuntimeUnavailable, err)
	case o.isOwn(city):
		return nil
	}
	o.forget(name)
	return &notOwnedError{session: name, socket: o.socket(), city: city}
}

// requireRead is require for the verbs that only read a session. They run many
// times in a pass, so a session a listing has just shown is not asked again.
func (o *cityOwner) requireRead(name string) error {
	if o == nil {
		return nil
	}
	if _, recent := o.recentlyOwn(name); recent {
		return nil
	}
	return o.require(name)
}

func (o *cityOwner) socket() string {
	if o.tm.cfg.SocketName == "" {
		return "default"
	}
	return o.tm.cfg.SocketName
}

// noServer reports that there is no tmux server to share: none runs, or tmux
// is not installed.
func noServer(err error) bool {
	return errors.Is(err, ErrNoServer) || errors.Is(err, exec.ErrNotFound)
}

// serverCity reads the server's mark. A server without one reads as empty.
func (o *cityOwner) serverCity(ctx context.Context) (string, error) {
	out, err := o.runMark(ctx, "show-options", "-sv", serverCityOption)
	if err != nil && strings.HasSuffix(err.Error(), "invalid option: "+serverCityOption) {
		return "", nil
	}
	return strings.TrimSpace(out), err
}

// runMark runs one tmux command on the server's mark. tmux expands the name of
// an option as a format, so under load it can lose the name and look up an
// empty one; the command is then run again. It must not be quiet: with -q tmux
// answers for the lost name as if the server carried no mark.
func (o *cityOwner) runMark(ctx context.Context, args ...string) (string, error) {
	for try := 1; ; try++ {
		out, err := o.tm.runCtx(ctx, args...)
		if err == nil || try == serverMarkTries || !lostOptionName(err) {
			return out, err
		}
	}
}

// lostOptionName reports that tmux looked up an empty option name. It calls
// one invalid or ambiguous at random: the flag that decides is never set.
func lostOptionName(err error) bool {
	text := err.Error()
	return strings.HasSuffix(text, "invalid option:") || strings.HasSuffix(text, "ambiguous option:")
}

// markServer records this city as the server's owner. The holder of the claim
// marks it whatever is on it, so the city still finds its socket when only
// another city's leftovers are there. Without the claim another city may be
// serving, so only an unmarked server with none but this city's sessions, the
// one this city just started, is marked.
func (o *cityOwner) markServer(ctx context.Context, claimed bool) error {
	city, err := o.serverCity(ctx)
	if err != nil || o.isOwn(city) {
		return err
	}
	if !claimed {
		if city != "" {
			return nil
		}
		found, err := o.sessions(ctx)
		if err != nil {
			return err
		}
		for _, s := range found {
			if !o.isOwn(s.city) {
				return nil
			}
		}
	}
	_, err = o.runMark(ctx, "set-option", "-s", serverCityOption, o.city)
	return err
}

// dropInheritedCity takes the city paths off the server's global environment.
// An older gc could start the server with one, and every session without a
// city of its own then showed that one.
func (o *cityOwner) dropInheritedCity(ctx context.Context) error {
	for _, key := range []string{cityPathEnv, ownerCityEnv} {
		if _, err := o.tm.runCtx(ctx, "set-environment", "-g", "-u", key); err != nil {
			return err
		}
	}
	o.mu.Lock()
	clear(o.globalCities)
	o.mu.Unlock()
	return nil
}

// inUse is the refusal to start on a server another city is using.
func (o *cityOwner) inUse(city string) error {
	if city == "" {
		city = "a path that could not be read"
	}
	return fmt.Errorf("tmux socket %q is in use by the city at %s; give this city a socket of its own: set [session] socket in %s",
		o.socket(), city, filepath.Join(o.city, "city.toml"))
}

// checkClaim refuses a server another city holds the claim on, and reports
// whether this city holds it. It asks the kernel, not tmux.
func (o *cityOwner) checkClaim() (own bool, err error) {
	if o == nil {
		return false, nil
	}
	holder, held, err := serverClaimHolder(o.claimPath())
	switch {
	case err != nil:
		return false, fmt.Errorf("reading who uses tmux socket %q: %w", o.socket(), err)
	case !held:
		return false, nil
	case !o.isOwn(holder):
		return false, o.inUse(holder)
	}
	return true, nil
}

// folderGone reports that a city's folder does not exist. A mark alone keeps
// the socket for a city that will start again; without its folder it cannot.
func folderGone(city string) bool {
	_, err := os.Stat(city)
	return errors.Is(err, os.ErrNotExist)
}

// checkServer refuses a server that holds another city's mark or sessions. The
// mark decides where there is one: the city it names is at home, also right
// after its supervisor crashed, and a leftover session makes no other city at
// home beside it. On a server no city has marked, an older gc's, a city is at
// home by its own sessions, unless a controller serves another city that has
// sessions there. A city without any there is refused either way: the other's
// supervisor may be on its way back.
func (o *cityOwner) checkServer(ctx context.Context) error {
	marked, err := o.serverCity(ctx)
	if noServer(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("reading who uses tmux socket %q: %w", o.socket(), err)
	}
	if o.isOwn(marked) {
		return nil
	}
	if marked != "" && !folderGone(marked) {
		return o.inUse(marked)
	}
	found, err := o.sessions(ctx)
	if noServer(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("reading who uses tmux socket %q: %w", o.socket(), err)
	}
	atHome := slices.ContainsFunc(found, func(s ownedSession) bool { return o.isOwn(s.city) })
	served := make(map[string]bool)
	for _, s := range found {
		if s.city == "" || o.isOwn(s.city) {
			continue
		}
		if _, asked := served[s.city]; !asked {
			served[s.city] = cityIsServed(s.city)
		}
		if !atHome || served[s.city] {
			return o.inUse(s.city)
		}
	}
	return nil
}

// admit asks whether this city may use the server, and reports whether it
// holds the claim. The holder is not asked anything more.
func (o *cityOwner) admit(ctx context.Context) (claimed bool, err error) {
	if o == nil {
		return false, nil
	}
	if claimed, err = o.checkClaim(); claimed || err != nil {
		return claimed, err
	}
	return false, o.checkServer(ctx)
}

// teardownServer kills the server only when nothing on it is anyone else's. A
// server it keeps stays marked as this city's, which admits the city again.
func (o *cityOwner) teardownServer(ctx context.Context) error {
	if _, err := o.checkClaim(); err != nil {
		return fmt.Errorf("tmux server on socket %q kept: %w", o.socket(), err)
	}
	found, err := o.sessions(ctx)
	if errors.Is(err, ErrNoServer) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("tmux server on socket %q kept: %w", o.socket(), err)
	}
	marked, err := o.serverCity(ctx)
	if err != nil {
		return fmt.Errorf("tmux server on socket %q kept: %w", o.socket(), err)
	}
	var others []string
	for _, s := range found {
		if !o.isOwn(s.city) {
			others = append(others, s.name)
		}
	}
	if len(others) > 0 {
		return fmt.Errorf("tmux server on socket %q kept: %d session(s) on it are not this city's: %s", o.socket(), len(others), strings.Join(others, ", "))
	}
	if marked != "" && !o.isOwn(marked) {
		return fmt.Errorf("tmux server on socket %q kept: it is the server of the city at %s", o.socket(), marked)
	}
	return o.tm.TeardownServer()
}

// UnownedSessions implements [runtime.CityServerProvider].
func (p *Provider) UnownedSessions() ([]runtime.UnownedSession, error) {
	if p.tm.owner == nil {
		return nil, nil
	}
	found, err := p.tm.owner.sessions(context.Background())
	if noServer(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var unowned []runtime.UnownedSession
	for _, s := range found {
		if !p.tm.owner.isOwn(s.city) {
			unowned = append(unowned, runtime.UnownedSession{Name: s.name, CityPath: s.city})
		}
	}
	return unowned, nil
}

// ReclaimSession implements [runtime.CityServerProvider].
func (p *Provider) ReclaimSession(name, instanceToken string) (bool, error) {
	o := p.tm.owner
	if o == nil || instanceToken == "" {
		return false, nil
	}
	city, err := o.sessionCity(context.Background(), name)
	if errors.Is(err, ErrSessionNotFound) || errors.Is(err, ErrNoServer) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("reading the owner of session %q: %w", name, err)
	}
	if city != "" {
		return false, nil
	}
	token, err := p.tm.GetEnvironment(name, "GC_INSTANCE_TOKEN")
	if err != nil && !errors.Is(err, errEnvUnset) {
		return false, fmt.Errorf("reading the instance token of session %q: %w", name, err)
	}
	if token != instanceToken {
		return false, nil
	}
	if err := p.tm.SetEnvironment(name, ownerCityEnv, o.city); err != nil {
		return false, fmt.Errorf("marking session %q: %w", name, err)
	}
	o.mu.Lock()
	clear(o.exactCity)
	o.mu.Unlock()
	p.cache.Invalidate()
	return true, nil
}

// CheckCityServer implements [runtime.CityServerProvider].
func (p *Provider) CheckCityServer() error {
	_, err := p.tm.owner.admit(context.Background())
	return err
}

// skipUnowned is the guard of the best-effort verbs, which treat a session
// this city does not have as nothing to do.
func (p *Provider) skipUnowned(name string) (bool, error) {
	err := p.tm.owner.require(name)
	if errors.Is(err, runtime.ErrSessionNotFound) {
		return true, nil
	}
	return err != nil, err
}

// listOwnSessionNames is [Tmux.listSessionNames] limited to the owner's
// sessions when the wrapper is bound to a city.
func (t *Tmux) listOwnSessionNames() ([]string, error) {
	if t.owner == nil {
		return t.listSessionNames()
	}
	found, err := t.owner.sessions(context.Background())
	if err != nil {
		return nil, err
	}
	var names []string
	for _, s := range found {
		if t.owner.isOwn(s.city) {
			names = append(names, s.name)
		}
	}
	return names, nil
}
