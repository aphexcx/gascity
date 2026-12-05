package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"

	"github.com/gastownhall/gascity/internal/apisocket"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/dashboardproxy"
	"github.com/spf13/cobra"
	"golang.org/x/term"
)

// openDashboardURLHook opens a page or address in the user's browser. It is a
// package variable so tests can stub the browser launch.
var openDashboardURLHook = openURL

// dashboardOutputIsTerminal reports whether gc dashboard's standard output is
// a terminal; tests replace it.
var dashboardOutputIsTerminal = dashboardStdoutIsTerminal

// dashboardIsTerminalFD reports whether fd is a terminal; tests replace it.
var dashboardIsTerminalFD = term.IsTerminal

// dashboardStdoutIsTerminal looks through the writer gc wraps os.Stdout in
// (fileWriterForSupervisorLog unwraps it) to the file, and asks whether that
// file is a terminal.
func dashboardStdoutIsTerminal(w io.Writer) bool {
	f, ok := fileWriterForSupervisorLog(w)
	return ok && dashboardIsTerminalFD(int(f.Fd()))
}

// dashboardNoTerminalLine is all gc dashboard prints when it has a dashboard
// to serve but no terminal is there to keep it running: it serves only while
// it runs in the foreground.
const dashboardNoTerminalLine = `gc dashboard serves the dashboard only while it runs in a terminal; run "gc dashboard" in a terminal to open it.`

const dashboardLong = `Serve the GC dashboard on a local port of its own and open it in your browser.

gc dashboard listens on 127.0.0.1 and ::1 at a port the system picks, under a
host name of its own for this run (gc-<random>.localhost), and passes every
request to the gc supervisor's API socket. On a machine with no IPv6 loopback
it says it needs both addresses and does not start. It prints one
address that carries a one-time token and opens it in your browser; the token
gives the browser a session and works once. The dashboard is served until you
press Ctrl-C, or until it stops serving on its own, which it reports before it
exits 1; nothing is left listening after that, and the next run prints a new
address.

With --no-open it serves and prints the address without opening a browser.
When standard output is not a terminal it prints one line naming the command
to run in a terminal, and ends. With no supervisor running, or one to restart,
it says what to run instead, in a terminal or not. "gc dashboard serve" is a
second name for the same command.`

// newDashboardCmd creates the "gc dashboard" command.
func newDashboardCmd(stdout, stderr io.Writer) *cobra.Command {
	var apiURL string
	var noOpen bool
	cmd := &cobra.Command{
		Use:   "dashboard",
		Short: "Serve the web dashboard on a local port and open it in your browser",
		Long:  dashboardLong,
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runDashboard(cmd.Context(), apiURL, noOpen, stdout, stderr)
		},
	}
	bindDashboardFlags(cmd, &apiURL, &noOpen)
	cmd.AddCommand(newDashboardServeCmd(stdout, stderr))
	return cmd
}

// newDashboardServeCmd creates "gc dashboard serve", a second name for
// "gc dashboard".
func newDashboardServeCmd(stdout, stderr io.Writer) *cobra.Command {
	var apiURL string
	var noOpen bool
	cmd := &cobra.Command{
		Use:   "serve",
		Short: "Serve the web dashboard on a local port (same as gc dashboard)",
		Long:  dashboardLong,
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runDashboard(cmd.Context(), apiURL, noOpen, stdout, stderr)
		},
	}
	bindDashboardFlags(cmd, &apiURL, &noOpen)
	return cmd
}

func bindDashboardFlags(cmd *cobra.Command, apiURL *string, noOpen *bool) {
	cmd.Flags().StringVar(apiURL, "api", "", "GC API base URL to pass requests to instead of the supervisor's socket")
	cmd.Flags().BoolVar(noOpen, "no-open", false, "serve and print the dashboard address without opening a browser")
}

// runDashboard serves the dashboard on its own local port until ctx ends or
// the process gets Ctrl-C or SIGTERM, and exits 1 if the proxy cannot start,
// printing why, or stops serving on its own first. With no API to reach it
// says what to do, terminal or not, and with no terminal on stdout the
// no-terminal line follows; with a dashboard to serve but no terminal on
// stdout it prints that line alone and ends instead; all of these exit 0.
func runDashboard(ctx context.Context, apiURLOverride string, noOpen bool, stdout, stderr io.Writer) error {
	upstream, err := resolveDashboardUpstream(apiURLOverride)
	terminal := dashboardOutputIsTerminal(stdout)
	if err != nil {
		if errors.Is(err, errSupervisorTCPListenerOff) {
			// The supervisor runs, its socket is not there, and it has no TCP
			// address either: a supervisor started before its socket existed.
			fmt.Fprintf(stdout, "The supervisor runs, but its API socket is not at %s; restart it (%q, then %q), then run %q again.\n", //nolint:errcheck // best-effort stdout
				supervisorAPISocketPath(), "gc supervisor stop", "gc supervisor start", "gc dashboard")
		} else {
			fmt.Fprintf(stdout, "The dashboard needs the gc supervisor; start it with %q, then run %q again.\n", "gc supervisor start", "gc dashboard") //nolint:errcheck // best-effort stdout
		}
		if !terminal {
			fmt.Fprintln(stdout, dashboardNoTerminalLine) //nolint:errcheck // best-effort stdout
		}
		return nil
	}
	if !terminal {
		fmt.Fprintln(stdout, dashboardNoTerminalLine) //nolint:errcheck // best-effort stdout
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	ctx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stop()

	srv, err := dashboardproxy.Start(dashboardproxy.Config{
		Upstream:     upstream.transport,
		UpstreamBase: upstream.base,
		Logf: func(format string, args ...any) {
			fmt.Fprintf(stderr, format+"\n", args...) //nolint:errcheck // best-effort stderr
		},
	})
	if err != nil {
		fmt.Fprintf(stderr, "gc dashboard: %v\n", err) //nolint:errcheck // best-effort stderr
		return errExit
	}
	defer srv.Close() //nolint:errcheck // closing listeners on the way out

	fmt.Fprintf(stdout, "Dashboard: %s\n", srv.EntryURL())                                                            //nolint:errcheck // best-effort stdout
	fmt.Fprintln(stdout, "gc dashboard serves it from this terminal until you press Ctrl-C; the address works once.") //nolint:errcheck // best-effort stdout

	if !noOpen {
		page := openDashboardPage(srv.EntryURL(), stdout, stderr)
		if page != nil {
			defer page.Remove() //nolint:errcheck // best-effort cleanup of the run's own page
			go func() {
				select {
				case <-srv.Entered():
				case <-ctx.Done():
				}
				_ = page.Remove()
			}()
		}
	}

	stopErr := srv.Wait(ctx)
	fmt.Fprintln(stdout, "Dashboard stopped.") //nolint:errcheck // best-effort stdout
	if stopErr != nil {
		// The proxy stopped serving on its own and its line on stderr says why.
		return errExit
	}
	return nil
}

// openDashboardPage opens the browser on a page, in a folder only this
// account can open, that forwards to entryURL, so the token is never in a
// process's arguments. It returns the page so the caller can remove it, or nil
// when the browser could not be opened; the printed address still works then.
func openDashboardPage(entryURL string, stdout, stderr io.Writer) *dashboardproxy.OpenPage {
	page, err := dashboardproxy.WriteOpenPage(os.TempDir(), entryURL)
	if err != nil {
		fmt.Fprintf(stderr, "gc dashboard: %v\n", err)                            //nolint:errcheck // best-effort stderr
		fmt.Fprintln(stdout, "Could not open a browser; open the address above.") //nolint:errcheck // best-effort stdout
		return nil
	}
	if err := openDashboardURLHook(page.Path()); err != nil {
		_ = page.Remove()
		fmt.Fprintln(stdout, "Could not open a browser; open the address above.") //nolint:errcheck // best-effort stdout
		return nil
	}
	return page
}

// dashboardUpstream is where the dashboard's proxy passes requests.
type dashboardUpstream struct {
	transport http.RoundTripper
	base      string
}

// resolveDashboardUpstream picks where the proxy passes requests: the --api
// address when given; otherwise the supervisor's API socket whenever the
// supervisor runs and its socket is there, whatever legacy_tcp_listener says;
// otherwise the TCP address of a running supervisor that has no socket yet
// (one not restarted onto this version). The dashboard's page is the
// supervisor's, so with no supervisor running there is nothing to serve.
func resolveDashboardUpstream(apiURLOverride string) (dashboardUpstream, error) {
	if override := strings.TrimSpace(apiURLOverride); override != "" {
		return dashboardUpstream{transport: newDashboardTCPTransport(), base: strings.TrimRight(override, "/")}, nil
	}
	if supervisorAliveHook() != 0 {
		if path := supervisorAPISocketPath(); apisocket.Present(path) {
			return dashboardUpstream{transport: apisocket.Transport(path), base: apisocket.BaseURL}, nil
		}
	}
	apiURL, err := resolveDashboardAPI("", nil, "")
	if err != nil {
		return dashboardUpstream{}, err
	}
	return dashboardUpstream{transport: newDashboardTCPTransport(), base: apiURL}, nil
}

// newDashboardTCPTransport is the transport for an API reached over TCP. It
// sets no response timeout, so the dashboard's streams stay open.
func newDashboardTCPTransport() http.RoundTripper {
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.Proxy = nil
	return t
}

func resolveDashboardContext(warningWriter ...io.Writer) (cityPath string, cfg *config.City, err error) {
	cityPath, err = resolveCity()
	if err != nil {
		if strings.TrimSpace(cityFlag) == "" && strings.Contains(err.Error(), "not in a city directory") {
			return "", nil, nil
		}
		return "", nil, err
	}
	cfg, err = loadCityConfig(cityPath, warningWriter...)
	if err != nil {
		return "", nil, err
	}
	return cityPath, cfg, nil
}

func resolveDashboardAPI(cityPath string, cfg *config.City, apiURLOverride string) (apiURL string, err error) {
	if override := strings.TrimSpace(apiURLOverride); override != "" {
		return strings.TrimRight(override, "/"), nil
	}

	if supervisorAliveHook() != 0 {
		baseURL, err := supervisorAPIBaseURL()
		if err != nil {
			return "", err
		}
		return strings.TrimRight(baseURL, "/"), nil
	}

	if cityPath == "" {
		return "", fmt.Errorf("could not auto-discover the supervisor API; start the supervisor with %q or pass --api explicitly", "gc supervisor start")
	}
	// Standalone-controller mode: the controller's API (cfg.API.Port)
	// now serves the same /v0/city/{cityName}/... surface as the
	// supervisor via api.NewSupervisorMux, so it is a valid target
	// for `gc dashboard`. Return the local address when the config
	// declares a listening port; the dashboard will call ListCities
	// to discover which city/cities are served.
	if hasStandaloneDashboardAPI(cfg) {
		return standaloneAPIBaseURL(cfg), nil
	}
	return "", fmt.Errorf("could not auto-discover the supervisor API for %q; start the supervisor with %q or pass --api explicitly", cityPath, "gc supervisor start")
}

func hasStandaloneDashboardAPI(cfg *config.City) bool {
	return cfg != nil && cfg.API.Port > 0 && cfg.API.LegacyTCPListenerEnabled()
}

// standaloneAPIBaseURL assembles the local URL of the controller's API.
// The controller publishes /v0/city/{cityName}/... routes, so the CLI
// can target it the same way it targets the supervisor.
//
// Bind normalization:
//   - "" → 127.0.0.1 (empty = default in config.API.BindOrDefault edge cases)
//   - "0.0.0.0" → 127.0.0.1 (listener accepts any v4; connect to loopback)
//   - "::" → ::1 (listener accepts any v6; connect to loopback)
//
// Non-wildcard binds (explicit 127.0.0.1, ::1, 192.168.x.x, 2001::...) are
// passed through unchanged. net.JoinHostPort wraps IPv6 literals in
// brackets so the URL parser sees `http://[::1]:8080/...` correctly;
// plain fmt.Sprintf would produce `http://::1:8080` which parses as
// host=":" port="1:8080" and fails.
func standaloneAPIBaseURL(cfg *config.City) string {
	bind := cfg.API.BindOrDefault()
	switch bind {
	case "", "0.0.0.0":
		bind = "127.0.0.1"
	case "::", "[::]":
		bind = "::1"
	}
	return "http://" + net.JoinHostPort(bind, strconv.Itoa(cfg.API.Port))
}
