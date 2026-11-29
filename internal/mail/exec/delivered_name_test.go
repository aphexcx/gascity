package exec //nolint:revive // internal package, always imported with alias

import (
	"errors"
	"os"
	osexec "os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/gastownhall/gascity/internal/mail"
	"github.com/gastownhall/gascity/internal/mail/mailtest"
)

// A city's hardened listener hands a mail a registered city's key delivered
// to a provider without the delivery capability, such as the MCP Agent Mail
// bridge, through Send, with the sender mail.DeliveredSender wrote. The bridge
// keeps a name and a token for each sender at that sender's name read as a
// path. A stamped sender that read as another sender's path would be sent,
// shown and cached as that sender.

// newMockBridge returns the MCP Agent Mail bridge against the repository's
// mock MCP server, and the city directory that holds its name and token
// caches.
func newMockBridge(t *testing.T) (*Provider, string) {
	t.Helper()
	if _, err := osexec.LookPath("jq"); err != nil {
		t.Skip("jq not on PATH")
	}
	scriptPath, err := findMCPScript()
	if err != nil {
		t.Skipf("MCP mail script not found: %v", err)
	}
	dir := t.TempDir()
	stateDir := filepath.Join(dir, "state")
	for _, sub := range []string{"agents", "messages", "contacts"} {
		if err := os.MkdirAll(filepath.Join(stateDir, sub), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(stateDir, "next_id"), []byte("1"), 0o644); err != nil {
		t.Fatal(err)
	}
	binDir := filepath.Join(dir, "bin")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(binDir, "curl"), []byte(mcpMockCurl(stateDir)), 0o755); err != nil {
		t.Fatal(err)
	}
	cityDir := filepath.Join(dir, "city")
	if err := os.MkdirAll(filepath.Join(cityDir, ".gc"), 0o755); err != nil {
		t.Fatal(err)
	}
	wrapperPath := filepath.Join(dir, "mail-provider")
	if err := os.WriteFile(wrapperPath, []byte(mcpWrapperWithCity(binDir, scriptPath, stateDir, cityDir)), 0o755); err != nil {
		t.Fatal(err)
	}
	return NewProvider(wrapperPath), cityDir
}

// bridgeCaches returns every file of the bridge's name and token caches under
// cityDir, by its path below the project's cache folder, with its content.
func bridgeCaches(t *testing.T, cityDir string) map[string]string {
	t.Helper()
	root := filepath.Join(cityDir, ".gc", "mail-cache")
	files := make(map[string]string)
	err := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		// Drop the project hash: name-map/<gc name> or agent-token/<gc name>.
		_, below, _ := strings.Cut(filepath.ToSlash(rel), "/")
		files[below] = string(data)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return files
}

func bridgeInbox(t *testing.T, p *Provider, recipient string) []string {
	t.Helper()
	msgs, err := p.Inbox(recipient)
	if err != nil {
		t.Fatalf("inbox of %s: %v", recipient, err)
	}
	froms := make([]string, 0, len(msgs))
	for _, m := range msgs {
		froms = append(froms, m.From)
	}
	return froms
}

// The bridge is never handed a delivered sender whose name reads as another
// sender's path: the stamp refuses it, so the listener refuses the delivery
// before any provider is asked. The local mayor's cached name and token stay
// its own and the recipient's inbox shows no mail from the mayor but the
// mayor's. A rig agent's name keeps its slash and stays inside the key's own
// folder of the caches.
func TestBridgeIsNeverHandedADeliveredNameThatIsAPath(t *testing.T) {
	p, cityDir := newMockBridge(t)
	if _, err := p.Send("mayor", "worker", "from the mayor", "body"); err != nil {
		t.Fatalf("the local mayor's send: %v", err)
	}
	mayors := bridgeCaches(t, cityDir)
	if mayors["name-map/mayor"] == "" || mayors["agent-token/mayor"] == "" {
		t.Fatalf("bridge caches after the mayor's send: %v, want the mayor's name and token", mayors)
	}

	for _, written := range mailtest.RefusedDeliveredNames("alpha") {
		stamped, err := mail.DeliveredSender("alpha", written)
		if errors.Is(err, mail.ErrDeliveredSenderName) && stamped == "" {
			continue
		}
		// What the listener hands this provider for the delivery.
		sent, sendErr := p.Send(stamped, "worker", "delivered under key alpha", "body")
		t.Errorf("written %q: stamped %q, %v (the bridge sent it as %q, %v); want the delivery refused before any provider",
			written, stamped, err, sent.From, sendErr)
	}

	after := bridgeCaches(t, cityDir)
	for path, content := range mayors {
		if after[path] != content {
			t.Errorf("bridge cache %s is %q after the deliveries, was %q", path, after[path], content)
		}
	}
	if froms := bridgeInbox(t, p, "worker"); len(froms) != 1 || froms[0] != "mayor" {
		t.Errorf("worker's inbox shows mail from %q, want the mayor's one mail", froms)
	}

	rigAgent, err := mail.DeliveredSender("alpha", mailtest.RigAgentName)
	if err != nil || rigAgent != "alpha/"+mailtest.RigAgentName {
		t.Fatalf("a rig agent's name stamped %q, %v; want alpha/%s", rigAgent, err, mailtest.RigAgentName)
	}
	if _, err := p.Send(rigAgent, "worker", "delivered under key alpha", "body"); err != nil {
		t.Fatalf("the bridge's send of %q: %v", rigAgent, err)
	}
	froms := bridgeInbox(t, p, "worker")
	slices.Sort(froms)
	if want := []string{rigAgent, "mayor"}; !slices.Equal(froms, want) {
		t.Errorf("worker's inbox shows mail from %q, want %q", froms, want)
	}
	after = bridgeCaches(t, cityDir)
	for path := range after {
		if _, ok := mayors[path]; !ok && !strings.HasPrefix(path, "name-map/alpha/") && !strings.HasPrefix(path, "agent-token/alpha/") {
			t.Errorf("bridge cache %s was written outside the key's own folder", path)
		}
	}
	if after["name-map/alpha/"+mailtest.RigAgentName] == "" {
		t.Errorf("bridge caches %v, want a name for %s", after, rigAgent)
	}
	for path, content := range mayors {
		if after[path] != content {
			t.Errorf("bridge cache %s is %q after the rig agent's mail, was %q", path, after[path], content)
		}
	}
}
