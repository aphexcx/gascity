package agent

import (
	"context"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/gastownhall/gascity/internal/api/genclient"
	"github.com/gastownhall/gascity/internal/mail"
	"github.com/gastownhall/gascity/internal/mailrelay/envelope"
)

// apiTimeout bounds one filing request to the city's own API.
const apiTimeout = 30 * time.Second

// problemIdempotencyMismatch is the city API's code for a key reused with
// another request body.
const problemIdempotencyMismatch = "idempotency-mismatch"

// problemMailNotFound is the city API's code for a mail it does not hold, an
// archived one included. A city that is not running answers 404 without it.
const problemMailNotFound = "mail-not-found"

// detailRecipientNotFound starts the city API's 400 detail when the address
// names no recipient: the words of the session lookup the route answers with.
const detailRecipientNotFound = "session not found"

// What one filing came to.
type filingKind int

const (
	// filingRetry: not filed; the place stays and the mail is tried again.
	filingRetry filingKind = iota
	// Only a mail-specific refusal may start the hold timer.
	filingAmbiguous
	filingTooLarge
	// filingFiled: the city holds the mail.
	filingFiled
	// filingMismatch: the sender city reused an id with other content; the
	// first mail stands and this one is passed.
	filingMismatch
	// filingRefused: the city says the fault is in the mail itself, so no
	// later try can file it; the mail is passed over.
	filingRefused
)

type filingResult struct {
	kind   filingKind
	id     string // the city's message id, when filed
	to     string // the recipient as the city resolved it, when filed
	detail string // why it was not filed, for the log
	// unfiled is set on filingRetry when the city holds nothing of this
	// filing: the request reached no city.
	unfiled bool
}

// cityMail files mail through the city's own mail API.
type cityMail struct {
	client *genclient.ClientWithResponses
	city   string
}

func newCityMail(s Settings, transport http.RoundTripper) (*cityMail, error) {
	client, err := genclient.NewClientWithResponses(s.APIURL, genclient.WithHTTPClient(&http.Client{
		Transport: transport, Timeout: apiTimeout, CheckRedirect: noRedirects,
	}))
	if err != nil {
		return nil, fmt.Errorf("setting %s: %w", SettingAPIURL, err)
	}
	return &cityMail{client: client, city: s.GCCity}, nil
}

// file stores one mail under its filing key. The sender is the sender city,
// a slash and the mail's own sender. There is no filing without the key. The
// request is sent once: what a broken connection leaves open is for the
// caller to know, and its next try settles it.
func (c *cityMail) file(ctx context.Context, key, senderCity string, m envelope.Mail) filingResult {
	from := senderCity + "/" + m.From
	body := genclient.SendMailJSONRequestBody{From: &from, To: m.To, Subject: m.Subject, Body: &m.Body}
	raw, err := c.client.SendMail(ctx, c.city, &genclient.SendMailParams{XGCRequest: "true", IdempotencyKey: &key}, body, sendOnce)
	if err != nil {
		reason := transportReason(ctx, err)
		return filingResult{kind: filingRetry, detail: "reason=" + reason, unfiled: reason == reasonUnreachable}
	}
	code := raw.StatusCode
	// The status decides; an answer body that does not parse only loses the
	// detail, so a filing answered 201 is a filing.
	resp, err := genclient.ParseSendMailResponse(raw)
	if err != nil {
		resp = &genclient.SendMailResponse{HTTPResponse: raw}
	}
	status := "status=" + strconv.Itoa(code)
	switch {
	case code == http.StatusCreated:
		r := filingResult{kind: filingFiled}
		if resp.JSON201 != nil {
			r.id, r.to = resp.JSON201.Id, resp.JSON201.To
		}
		return r
	case code == http.StatusUnprocessableEntity && problemCode(resp.ApplicationproblemJSON422) == problemIdempotencyMismatch:
		return filingResult{kind: filingMismatch, detail: status}
	case code == http.StatusRequestEntityTooLarge,
		code == http.StatusBadRequest && problemDetail(resp.ApplicationproblemJSON400) == mail.StoreSizeDetail,
		code == http.StatusUnprocessableEntity && (problemDetail(resp.ApplicationproblemJSON422) == mail.StoreSizeDetail || len(m.Body) > maxStoreBody):
		return filingResult{kind: filingTooLarge, detail: status + problemSuffix(resp)}
	case mailFault(code, resp):
		return filingResult{kind: filingRefused, detail: status + problemSuffix(resp)}
	case code == http.StatusBadRequest:
		detail := problemDetail(resp.ApplicationproblemJSON400)
		if strings.HasPrefix(detail, "ambiguous session identifier") || strings.HasPrefix(detail, "ambiguous address") || strings.HasPrefix(detail, "configured named session conflict") {
			return filingResult{kind: filingAmbiguous, detail: status + problemSuffix(resp)}
		}
	}
	// The mail route itself never answers 404: no such city runs there.
	return filingResult{kind: filingRetry, detail: status + problemSuffix(resp), unfiled: code == http.StatusNotFound}
}

// sendOnce keeps the HTTP transport from sending a request again by itself,
// as it does for one with an Idempotency-Key when a connection it used before
// breaks. Without GetBody it has no second body to send.
func sendOnce(_ context.Context, req *http.Request) error {
	req.GetBody = nil
	return nil
}

// lookUp asks the city what became of a filed mail: read, or not to be found.
// Both are false when the mail waits in the inbox or the city cannot say.
func (c *cityMail) lookUp(ctx context.Context, id string) (read, missing bool) {
	resp, err := c.client.GetV0CityByCityNameMailByIdWithResponse(ctx, c.city, id, nil)
	if err != nil {
		return false, false
	}
	return resp.JSON200 != nil && resp.JSON200.Read, problemCode(resp.ApplicationproblemJSON404) == problemMailNotFound
}

// mailFault reports whether the city's answer puts the fault in the mail
// itself: malformed or addressed to no recipient. Every other
// answer, a refusal included, can pass: the city's store was down, the
// address named two sessions for a moment, or the agent is not let in yet.
// That mail stays at the relay.
func mailFault(code int, resp *genclient.SendMailResponse) bool {
	switch code {
	case http.StatusUnprocessableEntity:
		return true
	case http.StatusBadRequest:
		return strings.HasPrefix(problemDetail(resp.ApplicationproblemJSON400), detailRecipientNotFound)
	}
	return false
}

func problemCode(p *genclient.ErrorModel) string {
	if p == nil || p.Code == nil {
		return ""
	}
	return *p.Code
}

func problemDetail(p *genclient.ErrorModel) string {
	if p == nil || p.Detail == nil {
		return ""
	}
	return *p.Detail
}

// problemSuffix names the city's problem code, never its detail, which can
// quote the request.
func problemSuffix(resp *genclient.SendMailResponse) string {
	for _, p := range []*genclient.ErrorModel{resp.ApplicationproblemJSON400, resp.ApplicationproblemJSON422} {
		if c := problemCode(p); c != "" {
			return " problem=" + c
		}
	}
	return ""
}
