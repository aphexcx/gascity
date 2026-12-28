package main

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/gastownhall/gascity/internal/beads/contract"
	"github.com/gastownhall/gascity/internal/doltauth"
)

const (
	// localServerHost is where bd looks for a server that nothing names.
	localServerHost = "127.0.0.1"
	// defaultBdDatabase is the database of a store that names none.
	defaultBdDatabase = "beads"
)

// serverHost gives the server of this machine one name.
func serverHost(host string) string {
	if host == "" || strings.EqualFold(host, "localhost") {
		return localServerHost
	}
	return host
}

// bdSettings is what bd keeps of a store in its metadata.json. The config.json that an
// older bd has in its place, and the central server.json of a machine, have these keys too.
type bdSettings struct {
	Mode     string `json:"dolt_mode"`
	Database string `json:"dolt_database"`
	Host     string `json:"dolt_server_host"`
	Port     int    `json:"dolt_server_port"`
	Socket   string `json:"dolt_server_socket"`
}

func (s bdSettings) proxied() bool { return strings.EqualFold(s.Mode, "proxied-server") }

func (s bdSettings) server() bool { return strings.EqualFold(s.Mode, "server") }

// readBdSettings reads one of those files. One that is not there says nothing.
func readBdSettings(path string) (settings bdSettings, found bool, err error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return bdSettings{}, false, nil
	}
	if err == nil {
		err = json.Unmarshal(data, &settings)
	}
	if err != nil {
		return bdSettings{}, false, fmt.Errorf("reading bd's settings in %s: %w", path, err)
	}
	return settings, true, nil
}

// storeSettings reads the settings of the store in a .beads directory, and reports
// whether they are still in the file of an older bd.
func storeSettings(dir string) (settings bdSettings, older bool, err error) {
	settings, found, err := readBdSettings(filepath.Join(dir, "metadata.json"))
	if err != nil || found {
		return settings, false, err
	}
	return readBdSettings(filepath.Join(dir, "config.json"))
}

// mayHaveDatabase reports whether the store in a .beads directory can be a server's
// database of that name. It goes by what the store says of itself, since bd rewrites the
// settings of an older workspace when it is asked about them.
func mayHaveDatabase(dir, database string) (bool, error) {
	settings, older, err := storeSettings(dir)
	if err != nil {
		return false, err
	}
	// bd 1.3 takes the name from the .env beside the store first.
	named := cmp.Or(doltauth.EnvFileValue(filepath.Join(dir, ".env"), bdServerDatabaseEnv), settings.Database, defaultBdDatabase)
	if !strings.EqualFold(named, database) && !strings.EqualFold(cmp.Or(settings.Database, defaultBdDatabase), database) {
		return false, nil
	}
	if older && settings.server() {
		return false, fmt.Errorf("%s has the settings of an older bd, which bd would rewrite if it were asked about them", dir)
	}
	return !older, nil
}

// setting asks bd what the yaml files say of a key, for a command on the store that
// selectors name.
func (s bdScope) setting(key string, selectors ...string) (string, error) {
	var answer struct {
		Value string `json:"value"`
	}
	err := s.ask(&answer, append(selectors[:len(selectors):len(selectors)], "--readonly"), "config", "get", key)
	return strings.TrimSpace(answer.Value), err
}

// routedOpen is bd opening the store at the end of a route, beside what its dolt show
// says of that store. Both go by the environment first, and then by the store's own
// metadata.json. After those the route goes by the central server.json, which dolt show
// does not read, and then by the yaml files of the workspace it started from, where dolt
// show goes by those of the store. The same holds for the .env that each side has.
type routedOpen struct {
	asked     bdScope
	selectors []string
	from      string     // the .beads directory of the workspace the route starts from
	dir       string     // that of the store
	named     bdSettings // the store's own
	shown     bdDatabase // what dolt show says
}

// isAsShown returns an error unless bd went where its dolt show says that the store is.
func (o routedOpen) isAsShown() error {
	checks := []func() error{o.dotEnv, o.mode}
	if !o.shown.Embedded && !listensOn(o.shown.Socket) {
		checks = []func() error{o.dotEnv, o.host, o.mode, o.port}
	}
	for _, check := range checks {
		if err := check(); err != nil {
			return err
		}
	}
	return nil
}

func (o routedOpen) env(variable string) string { return hookClaimEnvValue(o.asked.env, variable) }

// dotEnv checks that the .env files on both sides, each of which bd adds to the
// environment of a command there, send it to one server.
func (o routedOpen) dotEnv() error {
	var matter []string
	if !o.shown.Embedded {
		matter = append(matter, "BEADS_DOLT_SERVER_PORT", "BEADS_DOLT_SERVER_SOCKET")
	}
	if o.shown.Embedded || !o.named.server() {
		matter = append(matter, "BEADS_DOLT_SERVER_MODE", "BEADS_DOLT_SHARED_SERVER")
	} else if o.env("BEADS_DOLT_SERVER_PORT") == "" {
		matter = append(matter, "BEADS_DOLT_SHARED_SERVER") // that server is on a port of its own
	}
	for _, variable := range matter {
		followed, own := doltauth.EnvFileValue(filepath.Join(o.from, ".env"), variable), doltauth.EnvFileValue(filepath.Join(o.dir, ".env"), variable)
		if followed != own && o.env(variable) == "" {
			return fmt.Errorf("the .env files in %s and in %s differ on %s", o.from, o.dir, variable)
		}
	}
	return o.dotEnvHost()
}

// dotEnvHost looks at the host in the .env that the route goes by. bd 1.4 takes none from
// there, and what it shows of the workspace itself tells whether this bd does. The host in
// the store's own .env is in what dolt show says, and so is compared with the rest.
func (o routedOpen) dotEnvHost() error {
	const variable = "BEADS_DOLT_SERVER_HOST"
	followed := doltauth.EnvFileValue(filepath.Join(o.from, ".env"), variable)
	if followed == "" || o.env(variable) != "" || serverHost(followed) == serverHost(o.shown.Host) {
		return nil
	}
	workspace, err := o.asked.database(o.selectors...)
	if err == nil && !workspace.Embedded && workspace.Host == serverHost(followed) {
		err = fmt.Errorf("the .env in %s sends bd to the host %s for it, and its dolt show does not", o.from, followed)
	}
	return err
}

// both returns what the yaml files at the two ends of the route say of a key: those that
// the route goes by, and those of the store.
func (o routedOpen) both(key string) (followed, own string, err error) {
	if followed, err = o.asked.setting(key, o.selectors...); err == nil {
		own, err = o.asked.setting(key, "--db", o.dir)
	}
	return followed, own, err
}

// serverSettings are the yaml keys that send bd to a server for a store whose own
// metadata.json does not say, each with what it takes for that.
var serverSettings = map[string]func(value string) bool{
	"dolt.mode":          func(mode string) bool { return strings.EqualFold(mode, "server") },
	"dolt.shared-server": isOn,
	"dolt.host":          func(host string) bool { return !contract.DoltHostIsLocal(host) },
}

func isOn(value string) bool {
	on, err := strconv.ParseBool(value)
	return err == nil && on
}

// mode checks that bd opened a server's database where dolt show names a server, and an
// embedded one where it does not.
func (o routedOpen) mode() error {
	if o.env("BEADS_DOLT_SERVER_MODE") != "" || o.env("BEADS_DOLT_SHARED_SERVER") != "" || !contract.DoltHostIsLocal(o.env("BEADS_DOLT_SERVER_HOST")) {
		return nil
	}
	same := o.named.server() != o.shown.Embedded
	if o.named.Mode == "" {
		same = true
		for key, server := range serverSettings {
			followed, own, err := o.both(key)
			if err != nil {
				return err
			}
			same = same && server(followed) == server(own)
		}
	}
	if !same {
		return fmt.Errorf("the settings in %s and in %s differ on whether bd goes to a server for it", o.from, o.dir)
	}
	return nil
}

func (o routedOpen) host() error {
	if o.env("BEADS_DOLT_SERVER_HOST") != "" {
		return nil
	}
	host := o.named.Host
	if host == "" {
		central, _, err := readBdSettings(o.centralFile())
		if err != nil {
			return err
		}
		host = central.Host
	}
	if host == "" {
		var err error
		if host, err = o.asked.setting("dolt.host", o.selectors...); err != nil {
			return err
		}
	}
	if host = serverHost(host); host != o.shown.Host {
		return fmt.Errorf("bd goes by its route to the host %s for it, and its dolt show names a server on %s, host %s", host, o.shown, o.shown.Host)
	}
	return nil
}

// centralFile is where bd finds the host of the stores that name none, "" for nowhere.
func (o routedOpen) centralFile() string {
	if file := o.env("BEADS_CENTRAL_CONFIG"); file != "" {
		return o.asked.abs(file)
	}
	home := o.env("HOME")
	if home == "" {
		return ""
	}
	return filepath.Join(home, ".config", "beads", "server.json")
}

// port checks the port. Before the yaml files bd looks at files of the store's own, or of
// the server that workspaces share, and after them at the store's metadata.json.
func (o routedOpen) port() error {
	if o.env("BEADS_DOLT_SERVER_PORT") != "" {
		return nil
	}
	shown := strconv.Itoa(o.shown.Port)
	followed, own, err := o.both("dolt.port")
	if err != nil {
		return err
	}
	same := followed == own || cmp.Or(followed, strconv.Itoa(o.named.Port)) == shown
	if o.env("BEADS_DOLT_SHARED_SERVER") == "" {
		followed, own, err := o.both("dolt.shared-server")
		if err != nil {
			return err
		}
		same = same && isOn(followed) == isOn(own)
	}
	if !same {
		return fmt.Errorf("the settings in %s and in %s differ on the port, and bd's dolt show names a server on port %s", o.from, o.dir, shown)
	}
	return nil
}

// listensOn reports whether a server listens on a socket. When none does, bd goes to the
// host and the port.
func listensOn(socket string) bool {
	if socket == "" {
		return false
	}
	conn, err := net.DialTimeout("unix", socket, time.Second)
	if err != nil {
		return false
	}
	_ = conn.Close()
	return true
}
