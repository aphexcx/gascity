package api

import (
	"context"
	"errors"
	"log"
	"time"

	"github.com/gastownhall/gascity/internal/api/apierr"
	"github.com/gastownhall/gascity/internal/extmsg"
)

// Keep the synchronous verdict for fast sends, but never make an adapter
// wait for a busy ledger or terminal once the receipt is durable.
const inboundFastReply = 250 * time.Millisecond

func (s *Server) admitInbound(ctx context.Context, deps extmsg.InboundDeps, msg extmsg.ExternalInboundMessage) (*ExtMsgInboundOutput, error) {
	store := s.inboundReceiptStore()
	root, city := s.state.CityPath(), s.state.CityName()
	var fallback string
	if cfg := s.state.Config(); cfg != nil {
		fallback = cfg.ExtMsgDefaultRouteAgent(msg.Conversation.Provider, msg.Conversation.AccountID)
	}
	ids := deps.Services.InboundSessionIDs(msg.Conversation, fallback)
	st, turn, err := store.Admit(root, city, msg, ids)
	if err != nil {
		return nil, inboundRoutingError(err)
	}
	if turn == nil {
		out := inboundReceiptResponse(st, msg, nil, true)
		extmsg.EmitInboundDuplicate(deps, out.Body)
		return out, nil
	}

	type response struct {
		result *extmsg.InboundResult
		err    error
	}
	done := make(chan response, 1)
	s.backgroundTasks.Go(func() {
		defer turn.Finish()
		turn.Wait()
		// The request can disappear while a prior message or the transcript
		// write is outstanding. Only the terminal attempt uses the nudge timeout.
		result, routeErr := extmsg.HandleInboundNormalized(context.Background(), deps, msg)
		var delivery extmsg.InboundDelivery
		if routeErr != nil {
			log.Printf("extmsg: inbound routing failed (receipt=%s): %v", st.ReceiptID, routeErr)
			delivery = extmsg.FailedInboundDelivery(st.ReceiptID, routeErr.Error())
			s.announceUndelivered(msg.Conversation, msg.ProviderMessageID, turn.QueuedAt(), delivery.Members[0])
		} else {
			turn.Target = result.TargetSessionID
			members, err := s.extmsgNotifyInboundMembers(context.Background(), msg, turn)
			if err != nil {
				log.Printf("extmsg: inbound fan-out failed (receipt=%s): %v", st.ReceiptID, err)
				delivery = extmsg.FailedInboundDelivery(st.ReceiptID, err.Error())
			} else {
				delivery = extmsg.SummarizeInboundDelivery(st.ReceiptID, members)
			}
			result.Delivery = &delivery
		}
		if err := turn.Conclude(delivery); err != nil {
			// Keep the durable claim pending. An uncertain commit cannot license
			// another paste, even if the original caller is still here.
			log.Printf("extmsg: conclude receipt %s: %v", st.ReceiptID, err)
			done <- response{err: err}
			return
		}
		done <- response{result, routeErr}
	})

	timer := time.NewTimer(min(inboundFastReply, extmsgInboundReceiptBudget))
	defer timer.Stop()
	select {
	case reply := <-done:
		if reply.err != nil {
			return nil, inboundRoutingError(reply.err)
		}
		return &ExtMsgInboundOutput{Body: *reply.result}, nil
	case <-ctx.Done():
	case <-timer.C:
	}
	// The initial route may have been resolved since admission.
	current, err := store.ReadReceipt(root, city, "", st.ReceiptID)
	if err != nil {
		log.Printf("extmsg: refresh pending receipt %s: %v", st.ReceiptID, err)
		current = st
	}
	return inboundReceiptResponse(current, msg, turn.Settled(), false), nil
}

// inboundReceiptResponse answers a post from its receipt. While the receipt is
// pending, settled has the members that are done with the message already.
func inboundReceiptResponse(st extmsg.InboundReceiptStatus, msg extmsg.ExternalInboundMessage, settled map[string]extmsg.InboundDeliveryMember, duplicate bool) *ExtMsgInboundOutput {
	result := extmsg.InboundResult{Message: msg, Duplicate: duplicate, Delivery: st.Delivery}
	if len(st.SessionIDs) > 0 {
		result.TargetSessionID = st.SessionIDs[0]
	}
	if result.Delivery == nil {
		d := extmsg.PendingInboundDelivery(st.ReceiptID)
		for _, id := range st.SessionIDs {
			m, done := settled[id]
			if !done {
				m = extmsg.InboundDeliveryMember{SessionID: id, Status: extmsg.InboundDeliveryPending, QueuedAt: &st.BegunAt}
			}
			d.Members = append(d.Members, m)
		}
		result.Delivery = &d
	}
	return &ExtMsgInboundOutput{Body: result}
}

// Permanent validation errors must not wedge the adapter's ordered stream.
// A transient store failure must never be reported as a permanent drop.
func inboundRoutingError(err error) error {
	if errors.Is(err, extmsg.ErrInvalidInput) || errors.Is(err, extmsg.ErrInvalidConversation) || errors.Is(err, extmsg.ErrInvariantViolation) {
		return apierr.InvalidRequest.Msg(err.Error())
	}
	log.Printf("extmsg: inbound: %v", err)
	return apierr.Internal.Msg("cannot process inbound message")
}
