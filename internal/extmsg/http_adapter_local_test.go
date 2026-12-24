package extmsg

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"
)

// recordingTransport answers every request in-process and records it, so a
// test can tell an in-process callback from a network one.
type recordingTransport struct {
	mu       sync.Mutex
	requests []*http.Request
	bodies   []string
	reply    string
}

func (t *recordingTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	body, _ := io.ReadAll(req.Body)
	t.mu.Lock()
	t.requests = append(t.requests, req)
	t.bodies = append(t.bodies, string(body))
	t.mu.Unlock()
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(bytes.NewReader([]byte(t.reply))),
		Request:    req,
	}, nil
}

func (t *recordingTransport) seen() []*http.Request {
	t.mu.Lock()
	defer t.mu.Unlock()
	return append([]*http.Request(nil), t.requests...)
}

func testConversation() ConversationRef {
	return ConversationRef{Provider: "chat", AccountID: "acct", ConversationID: "c1", Kind: ConversationDM}
}

func TestHTTPAdapterDeliversToGCsOwnServicePathInProcess(t *testing.T) {
	for _, callback := range []string{
		"http://127.0.0.1:1/v0/city/alpha/svc/chat",
		"http://localhost:8372/v0/city/alpha/svc/chat",
		"http://[::1]:9443/v0/city/alpha/svc/chat/v2",
	} {
		t.Run(callback, func(t *testing.T) {
			local := &recordingTransport{reply: `{"message_id":"m1","delivered":true}`}
			adapter := NewHTTPAdapter("chat/acct", callback, AdapterCapabilities{}).WithLocalTransport("alpha", local)

			receipt, err := adapter.Publish(context.Background(), PublishRequest{Conversation: testConversation(), Text: "hello"})
			if err != nil {
				t.Fatalf("Publish: %v", err)
			}
			if !receipt.Accepted() || receipt.MessageID != "m1" {
				t.Fatalf("receipt = %+v, want delivered m1 through the in-process transport", receipt)
			}
			seen := local.seen()
			if len(seen) != 1 {
				t.Fatalf("in-process requests = %d, want 1", len(seen))
			}
			u, err := url.Parse(callback)
			if err != nil {
				t.Fatal(err)
			}
			if got, want := seen[0].URL.Path, u.Path+"/publish"; got != want {
				t.Fatalf("in-process path = %q, want the service's publish path", got)
			}
			if seen[0].Header.Get(csrfHeaderName) == "" {
				t.Fatal("in-process publish lacks the X-GC-Request header the service proxy requires")
			}
			if !strings.Contains(local.bodies[0], `"hello"`) {
				t.Fatalf("in-process body = %q, want the message text", local.bodies[0])
			}
		})
	}
}

func TestHTTPAdapterAsksGCsOwnServicePathForAChildConversationInProcess(t *testing.T) {
	local := &recordingTransport{reply: `{"provider":"chat","account_id":"acct","conversation_id":"c1-child","kind":"thread"}`}
	adapter := NewHTTPAdapter("chat/acct", "http://127.0.0.1:1/v0/city/alpha/svc/chat", AdapterCapabilities{}).WithLocalTransport("alpha", local)

	child, err := adapter.EnsureChildConversation(context.Background(), testConversation(), "label")
	if err != nil {
		t.Fatalf("EnsureChildConversation: %v", err)
	}
	if child.ConversationID != "c1-child" {
		t.Fatalf("child = %+v, want c1-child", child)
	}
	if seen := local.seen(); len(seen) != 1 || seen[0].URL.Path != "/v0/city/alpha/svc/chat/child-conversation" {
		t.Fatalf("in-process requests = %v, want one to the child-conversation path", seen)
	}
}

func TestNamesOwnServicePathMatchesOnlyGCsServicePathOnALoopbackHost(t *testing.T) {
	for callback, want := range map[string]bool{
		"http://127.0.0.1:8372/v0/city/alpha/svc/chat":         true,
		"http://127.0.0.1:1/v0/city/alpha/svc/chat/extra":      true,
		"http://localhost/v0/city/alpha/svc/chat":              true,
		"http://[::1]:9443/v0/city/alpha/svc/chat":             true,
		"http://127.0.0.1:8372/adapter":                        false, // loopback, not gc's service path
		"http://127.0.0.1:8372/v0/city/alpha/svcx/chat":        false, // not /svc/
		"http://127.0.0.1:8372/v0/city/alpha/svc":              false, // no service name
		"http://127.0.0.1:8372/v0/city/alpha/svc/":             false, // empty service name
		"http://127.0.0.1:8372/v0/city//svc/chat":              false, // no city name
		"http://127.0.0.1:8372/v1/city/alpha/svc/chat":         false, // not gc's API version
		"http://127.0.0.1:8372/x/v0/city/alpha/svc/chat":       false, // gc's path is not the URL's own
		"http://192.0.2.1:8372/v0/city/alpha/svc/chat":         false, // not a loopback host
		"http://gc.example/v0/city/alpha/svc/chat":             false, // a name other than localhost
		"https://127.0.0.1:8372/v0/city/alpha/svc/chat":        false, // not plain http
		"http://user:pw@127.0.0.1:8372/v0/city/alpha/svc/chat": false, // carries credentials
		"http://127.0.0.1:8372/v0/city/beta/svc/chat":          false, // another city's service
		"http://127.0.0.1:8372/v0/city/alpha/svc/chat/":        false, // an empty segment
		"http://127.0.0.1:8372/v0/city/alpha/svc/chat/./x":     false, // a "." segment
		"http://127.0.0.1:8372/v0/city/alpha/svc/chat/../x":    false, // a ".." segment
		"http://127.0.0.1:8372/v0/city/alpha/svc/ch%61t":       false, // an escaped spelling
		"http://127.0.0.1:8372/v0/city/alpha/svc/chat?x=1":     false, // a query
		"http://127.0.0.1:8372/v0/city/alpha/svc/chat?":        false, // an empty query
		"http://127.0.0.1:8372/v0/city/alpha/svc/chat#top":     false, // a fragment
		"":            false,
		"::not a url": false,
	} {
		if got := namesOwnServicePath(callback, "alpha"); got != want {
			t.Errorf("namesOwnServicePath(%q) = %v, want %v", callback, got, want)
		}
	}
}

// closedLoopbackCallback names a loopback port nothing listens on (port 1), so
// a network attempt fails at once with a transient receipt and needs no server.
const closedLoopbackCallback = "http://127.0.0.1:1"

func TestHTTPAdapterKeepsOtherCallbacksOnTheNetwork(t *testing.T) {
	local := &recordingTransport{reply: `{"delivered":true}`}
	adapter := NewHTTPAdapter("chat/acct", closedLoopbackCallback+"/adapter", AdapterCapabilities{}).WithLocalTransport("alpha", local)
	receipt, err := adapter.Publish(context.Background(), PublishRequest{Conversation: testConversation(), Text: "hello"})
	if err != nil {
		t.Fatalf("Publish: %v", err)
	}
	if seen := local.seen(); len(seen) != 0 {
		t.Fatalf("a callback outside gc's service path went in-process (%d requests)", len(seen))
	}
	if receipt.Delivered == nil || receipt.Accepted() || receipt.FailureKind != PublishFailureTransient {
		t.Fatalf("receipt = %+v, want the transient failure of a network attempt on a closed port", receipt)
	}
}

func TestHTTPAdapterWithoutALocalTransportUsesTheNetwork(t *testing.T) {
	adapter := NewHTTPAdapter("chat/acct", closedLoopbackCallback+"/v0/city/alpha/svc/chat", AdapterCapabilities{}).WithLocalTransport("alpha", nil)
	receipt, err := adapter.Publish(context.Background(), PublishRequest{Conversation: testConversation(), Text: "hello"})
	if err != nil {
		t.Fatalf("Publish: %v", err)
	}
	if receipt.Delivered == nil || receipt.Accepted() || receipt.FailureKind != PublishFailureTransient {
		t.Fatalf("receipt = %+v, want the transient failure of a network attempt on a closed port", receipt)
	}
}
