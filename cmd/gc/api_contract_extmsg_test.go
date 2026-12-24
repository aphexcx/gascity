package main

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/api/genclient"
)

// contractExtmsgFamily covers external messaging: adapter registry, a
// conversation binding to a session, groups and participants, normalized
// inbound into the transcript, outbound, and teardown — each mutation
// checked on its read path.
func contractExtmsgFamily(t *testing.T, h *contractHarness) {
	c, ctx, city := h.client, h.ctx, contractCityName
	sess := h.createAgentSession(t, "contract extmsg")
	conv := genclient.ConversationRef{Provider: "contract", AccountId: "acct-1", ScopeId: "scope-1", ConversationId: "conv-1", Kind: genclient.Room}

	reg, err := c.RegisterExtmsgAdapterWithResponse(ctx, city, &genclient.RegisterExtmsgAdapterParams{XGCRequest: contractCSRF},
		genclient.RegisterExtmsgAdapterJSONRequestBody{Provider: conv.Provider, AccountId: conv.AccountId, Name: ptr("contract-adapter")})
	expectStatus(t, "register adapter", reg, err, http.StatusCreated)
	adapters, err := c.GetV0CityByCityNameExtmsgAdaptersWithResponse(ctx, city)
	expectStatus(t, "list adapters", adapters, err, http.StatusOK)
	if !strings.Contains(string(adapters.Body), "contract-adapter") {
		t.Fatalf("adapter list missing contract-adapter: %s", adapters.Body)
	}

	bound, err := c.PostV0CityByCityNameExtmsgBindWithResponse(ctx, city, &genclient.PostV0CityByCityNameExtmsgBindParams{XGCRequest: contractCSRF},
		genclient.PostV0CityByCityNameExtmsgBindJSONRequestBody{SessionId: ptr(sess.Id), Conversation: &conv})
	expectStatus(t, "bind conversation", bound, err, http.StatusOK)
	bindings, err := c.GetV0CityByCityNameExtmsgBindingsWithResponse(ctx, city, &genclient.GetV0CityByCityNameExtmsgBindingsParams{SessionId: ptr(sess.Id)})
	expectStatus(t, "list bindings", bindings, err, http.StatusOK)
	if !strings.Contains(string(bindings.Body), conv.ConversationId) {
		t.Fatalf("bindings for %s missing %s: %s", sess.Id, conv.ConversationId, bindings.Body)
	}

	group, err := c.EnsureExtmsgGroupWithResponse(ctx, city, &genclient.EnsureExtmsgGroupParams{XGCRequest: contractCSRF},
		genclient.EnsureExtmsgGroupJSONRequestBody{RootConversation: &conv, Mode: ptr("launcher"), DefaultHandle: ptr("contract")})
	expectStatus(t, "ensure group", group, err, http.StatusCreated)
	groupID := mustJSON(t, "ensure group", group.JSON201, group).ID
	groups, err := c.GetV0CityByCityNameExtmsgGroupsWithResponse(ctx, city, &genclient.GetV0CityByCityNameExtmsgGroupsParams{
		Provider: ptr(conv.Provider), AccountId: ptr(conv.AccountId), ScopeId: ptr(conv.ScopeId), ConversationId: ptr(conv.ConversationId), Kind: ptr(string(conv.Kind)),
	})
	expectStatus(t, "list groups", groups, err, http.StatusOK)
	if !strings.Contains(string(groups.Body), groupID) {
		t.Fatalf("groups missing %s: %s", groupID, groups.Body)
	}
	joined, err := c.PostV0CityByCityNameExtmsgParticipantsWithResponse(ctx, city, &genclient.PostV0CityByCityNameExtmsgParticipantsParams{XGCRequest: contractCSRF},
		genclient.PostV0CityByCityNameExtmsgParticipantsJSONRequestBody{GroupId: groupID, Handle: "contract", SessionId: sess.Id})
	expectStatus(t, "upsert participant", joined, err, http.StatusOK)

	inbound, err := c.PostV0CityByCityNameExtmsgInboundWithResponse(ctx, city, &genclient.PostV0CityByCityNameExtmsgInboundParams{XGCRequest: contractCSRF},
		genclient.PostV0CityByCityNameExtmsgInboundJSONRequestBody{Message: &genclient.ExternalInboundMessage{
			Actor:             genclient.ExternalActor{Id: "user-1", DisplayName: "Contract User"},
			Conversation:      conv,
			ProviderMessageId: "msg-1",
			ReceivedAt:        time.Now().UTC(),
			Text:              "hello from the contract suite",
		}})
	expectStatus(t, "inbound message", inbound, err, http.StatusOK)
	// The inbound response names the receipt of its delivery, and the receipt
	// stays queryable afterwards: under the same id it reads back pending or
	// concluded, and an id nobody issued reads back the definite state
	// unknown, which is a 200 and never a 404.
	delivery := mustJSON(t, "inbound message", inbound.JSON200, inbound).Delivery
	if delivery == nil || delivery.ReceiptId == "" {
		t.Fatalf("inbound response names no delivery receipt: %s", contractBody(inbound))
	}
	receipt, err := c.GetV0CityByCityNameExtmsgInboundReceiptsByReceiptIdWithResponse(ctx, city, delivery.ReceiptId)
	expectStatus(t, "inbound receipt", receipt, err, http.StatusOK)
	if r := mustJSON(t, "inbound receipt", receipt.JSON200, receipt); r.ReceiptId != delivery.ReceiptId || r.State == genclient.InboundReceiptStatusStateUnknown {
		t.Fatalf("receipt %s reads back %s", delivery.ReceiptId, contractBody(receipt))
	}
	noReceipt, err := c.GetV0CityByCityNameExtmsgInboundReceiptsByReceiptIdWithResponse(ctx, city, "no-such-receipt")
	expectStatus(t, "unknown inbound receipt", noReceipt, err, http.StatusOK)
	if r := mustJSON(t, "unknown inbound receipt", noReceipt.JSON200, noReceipt); r.State != genclient.InboundReceiptStatusStateUnknown {
		t.Fatalf("receipt nobody issued reads back %s, want state unknown", contractBody(noReceipt))
	}
	// An adapter that lost the response looks the receipt up by the message it
	// posted: the same conversation and provider message id read back the same
	// receipt, and a message nobody posted reads back state unknown.
	byMessage, err := c.GetV0CityByCityNameExtmsgInboundReceiptsWithResponse(ctx, city, &genclient.GetV0CityByCityNameExtmsgInboundReceiptsParams{
		Provider: conv.Provider, AccountId: conv.AccountId, ScopeId: conv.ScopeId, ConversationId: conv.ConversationId, Kind: conv.Kind, ProviderMessageId: "msg-1",
	})
	expectStatus(t, "inbound receipt by message", byMessage, err, http.StatusOK)
	if r := mustJSON(t, "inbound receipt by message", byMessage.JSON200, byMessage); r.ReceiptId != delivery.ReceiptId || r.State == genclient.InboundReceiptStatusStateUnknown {
		t.Fatalf("receipt of msg-1 reads back %s, want %s", contractBody(byMessage), delivery.ReceiptId)
	}
	noMessage, err := c.GetV0CityByCityNameExtmsgInboundReceiptsWithResponse(ctx, city, &genclient.GetV0CityByCityNameExtmsgInboundReceiptsParams{
		Provider: conv.Provider, AccountId: conv.AccountId, ScopeId: conv.ScopeId, ConversationId: conv.ConversationId, Kind: conv.Kind, ProviderMessageId: "no-such-message",
	})
	expectStatus(t, "unknown inbound message receipt", noMessage, err, http.StatusOK)
	if r := mustJSON(t, "unknown inbound message receipt", noMessage.JSON200, noMessage); r.State != genclient.InboundReceiptStatusStateUnknown {
		t.Fatalf("receipt of a message nobody posted reads back %s, want state unknown", contractBody(noMessage))
	}
	transcript, err := c.GetV0CityByCityNameExtmsgTranscriptWithResponse(ctx, city, &genclient.GetV0CityByCityNameExtmsgTranscriptParams{
		Provider: ptr(conv.Provider), AccountId: ptr(conv.AccountId), ScopeId: ptr(conv.ScopeId), ConversationId: ptr(conv.ConversationId), Kind: ptr(string(conv.Kind)),
	})
	expectStatus(t, "transcript", transcript, err, http.StatusOK)
	if !strings.Contains(string(transcript.Body), "hello from the contract suite") {
		t.Fatalf("transcript missing the inbound message: %s", transcript.Body)
	}
	acked, err := c.PostV0CityByCityNameExtmsgTranscriptAckWithResponse(ctx, city, &genclient.PostV0CityByCityNameExtmsgTranscriptAckParams{XGCRequest: contractCSRF},
		genclient.PostV0CityByCityNameExtmsgTranscriptAckJSONRequestBody{SessionId: sess.Id, Conversation: &conv, Sequence: ptr(int64(1))})
	expectStatus(t, "transcript ack", acked, err, http.StatusOK)

	// An absent key has no delivery evidence. The registered adapter has no
	// callback, so sending with the same key should then yield a refusal.
	lookup := &genclient.GetV0CityByCityNameExtmsgOutboundReceiptParams{SessionId: sess.Id, IdempotencyKey: "contract-reply"}
	before, err := c.GetV0CityByCityNameExtmsgOutboundReceiptWithResponse(ctx, city, lookup)
	expectStatus(t, "unknown outbound receipt", before, err, http.StatusOK)
	if r := mustJSON(t, "unknown outbound receipt", before.JSON200, before); r.Delivered != nil || r.FailureKind != "unknown" {
		t.Fatalf("unknown outbound receipt: %s", contractBody(before))
	}
	outbound, err := c.PostV0CityByCityNameExtmsgOutboundWithResponse(ctx, city, &genclient.PostV0CityByCityNameExtmsgOutboundParams{XGCRequest: contractCSRF},
		genclient.PostV0CityByCityNameExtmsgOutboundJSONRequestBody{SessionId: sess.Id, Conversation: &conv, Text: ptr("reply"), IdempotencyKey: &lookup.IdempotencyKey})
	expectStatus(t, "outbound message", outbound, err, http.StatusOK)
	refused, err := c.GetV0CityByCityNameExtmsgOutboundReceiptWithResponse(ctx, city, lookup)
	expectStatus(t, "outbound receipt", refused, err, http.StatusOK)
	if r := mustJSON(t, "outbound receipt", refused.JSON200, refused); r.Delivered == nil || *r.Delivered || r.FailureKind != "unsupported" {
		t.Fatalf("outbound refusal: %s", contractBody(refused))
	}

	left, err := c.DeleteV0CityByCityNameExtmsgParticipantsWithResponse(ctx, city, &genclient.DeleteV0CityByCityNameExtmsgParticipantsParams{XGCRequest: contractCSRF},
		genclient.DeleteV0CityByCityNameExtmsgParticipantsJSONRequestBody{GroupId: groupID, Handle: "contract"})
	expectStatus(t, "remove participant", left, err, http.StatusOK)
	unbound, err := c.PostV0CityByCityNameExtmsgUnbindWithResponse(ctx, city, &genclient.PostV0CityByCityNameExtmsgUnbindParams{XGCRequest: contractCSRF},
		genclient.PostV0CityByCityNameExtmsgUnbindJSONRequestBody{SessionId: ptr(sess.Id), Conversation: &conv})
	expectStatus(t, "unbind conversation", unbound, err, http.StatusOK)
	after, err := c.GetV0CityByCityNameExtmsgBindingsWithResponse(ctx, city, &genclient.GetV0CityByCityNameExtmsgBindingsParams{SessionId: ptr(sess.Id)})
	expectStatus(t, "list bindings after unbind", after, err, http.StatusOK)
	if strings.Contains(string(after.Body), conv.ConversationId) {
		t.Fatalf("binding still listed after unbind: %s", after.Body)
	}
	unreg, err := c.DeleteV0CityByCityNameExtmsgAdaptersWithResponse(ctx, city, &genclient.DeleteV0CityByCityNameExtmsgAdaptersParams{XGCRequest: contractCSRF},
		genclient.DeleteV0CityByCityNameExtmsgAdaptersJSONRequestBody{Provider: conv.Provider, AccountId: conv.AccountId})
	expectStatus(t, "unregister adapter", unreg, err, http.StatusOK)
}
