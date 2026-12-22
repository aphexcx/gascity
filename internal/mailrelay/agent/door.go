package agent

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/gastownhall/gascity/internal/api/genclient"
	"github.com/gastownhall/gascity/internal/clientauth"
	"github.com/gastownhall/gascity/internal/mailrelay/envelope"
)

// The door is where the city's own gc hands the agent mail for a peer city.
// A context whose city is the peer's relay id and whose address is the door
// turns gc mail send --context <peer>, and gc mail reply to a mail from that
// peer, into the one call the door answers: gc's own mail send, a POST to
// /v0/city/{peer}/mail. The door seals that mail as this city and posts it to
// the relay, so it answers only a request that carries the door token, which
// only the city's user can read and which is new at each start. Every other
// call is refused, and nothing is kept to send later.

const (
	doorTokenFile  = "door-token"
	doorTokenBytes = 32
	// doorCredentialLife is how long gc may keep the token door-token hands
	// it before it asks again.
	doorCredentialLife = time.Hour
	// doorSendLimit bounds one send, inside the 30 seconds gc's client waits
	// for the answer.
	doorSendLimit = 25 * time.Second
	// maxDoorBody bounds a request: a mail at the relay's limit, with room
	// for JSON escapes.
	maxDoorBody        = 8 * envelope.MaxMailSize
	maxDoorHeaderBytes = 16 << 10
	// maxLoggedPath bounds how much of a refused path, or of a peer that is
	// no relay city id, a log line or a refusal carries.
	maxLoggedPath = 120
)

// doorOnlyMail is the door's answer to every call but a mail send.
const doorOnlyMail = "this address carries mail only: it takes gc mail send to a peer city, and gc mail reply to a mail from that city, and nothing else"

// checkDoor accepts no door, or a loopback IP address and a port. The door
// sends as the city whatever it is handed, so it must never be reachable
// from another machine. A host name is refused: what it resolves to is not
// the agent's to check.
func checkDoor(addr string) error {
	if addr == "" {
		return nil
	}
	host, port, err := net.SplitHostPort(addr)
	if err == nil {
		_, err = strconv.ParseUint(port, 10, 16)
	}
	if ip := net.ParseIP(host); err != nil || ip == nil || !ip.IsLoopback() {
		return fmt.Errorf("setting %s must be a loopback address and a port, such as 127.0.0.1:8471", SettingDoor)
	}
	return nil
}

// renewDoorToken makes a new door token in place of any before it: 32
// bytes from crypto/rand, as hex, in a file only the city's user can read.
func renewDoorToken(stateDir string) (string, error) {
	b := make([]byte, doorTokenBytes)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("making the door token: %w", err)
	}
	token := hex.EncodeToString(b)
	if err := writeFile(stateDir, doorTokenFile, []byte(token+"\n"), privateFileMode, true); err != nil {
		return "", fmt.Errorf("saving the door token: %w", err)
	}
	return token, nil
}

// readDoorToken reads the door token. It refuses a file the group or others
// can reach, and one that does not hold a token as run makes it.
func readDoorToken(stateDir string) (string, error) {
	path := filepath.Join(stateDir, doorTokenFile)
	data, err := readPrivateFile(path, "door token")
	if err != nil {
		return "", err
	}
	token := strings.TrimSpace(string(data))
	if b, err := hex.DecodeString(token); err != nil || len(b) != doorTokenBytes {
		return "", fmt.Errorf("door token %s does not hold %d bytes as hex", path, doorTokenBytes)
	}
	return token, nil
}

// removeDoorToken removes the door token, if there is one.
func removeDoorToken(stateDir string) error {
	if err := os.Remove(filepath.Join(stateDir, doorTokenFile)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("removing the door token: %w", err)
	}
	return nil
}

// DoorCredential returns the door token in the shape gc reads from a
// context's credential command, good for an hour. It only reads the token:
// run makes it.
func DoorCredential(s Settings, now time.Time) (clientauth.ExecResult, error) {
	if err := required(SettingStateDir, s.StateDir); err != nil {
		return clientauth.ExecResult{}, err
	}
	token, err := readDoorToken(s.StateDir)
	if errors.Is(err, os.ErrNotExist) {
		return clientauth.ExecResult{}, fmt.Errorf("no door token in %s: run makes it each time it starts with the %s setting, and removes it when it stops", s.StateDir, SettingDoor)
	}
	if err != nil {
		return clientauth.ExecResult{}, err
	}
	return clientauth.ExecResult{Token: token, ExpirationTimestamp: now.Add(doorCredentialLife).UTC().Format(time.RFC3339)}, nil
}

// openDoor listens on the door's address, makes a new door token, and
// serves the door until the returned stop is called. The door sends with the
// run's signing key and relay client. A token taken while the door was down,
// by whoever held its port then, is refused once it is back. Stop removes
// the token before the listener closes, so gc has none to hand whoever takes
// the port next; a send in flight was checked against the token in memory.
// It then ends the sends in flight before it waits for them, so none
// outlives the run.
func (r *receiver) openDoor(ctx context.Context, signer ed25519.PrivateKey) (func() error, error) {
	l, err := net.Listen("tcp", r.s.Door)
	if err != nil {
		return nil, fmt.Errorf("door: %w", err)
	}
	token, err := renewDoorToken(r.s.StateDir)
	if err != nil {
		// A write that failed after its rename leaves a token: it goes
		// before the port does.
		return nil, errors.Join(err, removeDoorToken(r.s.StateDir), l.Close())
	}
	dr := &door{
		city: r.s.City, gcCity: r.s.GCCity, token: []byte(token),
		sender: newSender(r.s, r.d, signer, r.relay), log: r.log, now: r.d.Now,
	}
	ctx, cancel := context.WithCancel(ctx)
	stop := serve(l, &http.Server{
		Handler: dr, ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 10 * time.Second,
		WriteTimeout: doorSendLimit + 5*time.Second, IdleTimeout: time.Minute, MaxHeaderBytes: maxDoorHeaderBytes,
		BaseContext: func(net.Listener) context.Context { return ctx },
		ErrorLog:    log.New(serverErrors{r.log}, "", 0),
	})
	r.log.printf("door listen=%s", l.Addr())
	return func() error {
		err := removeDoorToken(r.s.StateDir)
		cancel()
		return errors.Join(err, stop())
	}, nil
}

// serverErrors writes the door's HTTP server errors to the agent's log.
type serverErrors struct{ log eventLog }

func (e serverErrors) Write(p []byte) (int, error) {
	e.log.printf("door-error %s", strings.TrimSpace(string(p)))
	return len(p), nil
}

// door answers gc's mail sends to peer cities for one city.
type door struct {
	city   string // this city's id on the relay
	gcCity string // this city's name in gc
	token  []byte
	sender *sender
	log    eventLog
	now    func() time.Time
}

// doorRefusal is a request the door does not send, and its answer.
type doorRefusal struct {
	status int
	reason string // for the log line
	detail string // for the caller
	field  string // the body field the caller must drop, when that is why
}

func (dr *door) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if !dr.authorized(r) {
		dr.log.printf("door-refused status=%d reason=token", http.StatusUnauthorized)
		writeProblem(w, doorRefusal{
			status: http.StatusUnauthorized,
			detail: "this door needs the city's current door token: the context's credential_command must be gc-mail-relay door-token, and a token from before the agent last started is refused",
		})
		return
	}
	peer, ok := mailPeer(r.URL.Path)
	if r.Method != http.MethodPost || !ok {
		dr.log.printf("door-refused status=%d reason=mail-only method=%q path=%q", http.StatusNotFound, r.Method, clipped(r.URL.Path))
		writeProblem(w, doorRefusal{status: http.StatusNotFound, detail: doorOnlyMail})
		return
	}
	dr.send(w, r, peer)
}

// authorized reports whether r carries the door token as its bearer. The
// comparison takes the same time wherever two tokens of one length differ.
func (dr *door) authorized(r *http.Request) bool {
	scheme, token, ok := strings.Cut(r.Header.Get("Authorization"), " ")
	return ok && strings.EqualFold(scheme, "Bearer") && subtle.ConstantTimeCompare([]byte(token), dr.token) == 1
}

// mailPeer returns the {peer} of a path /v0/city/{peer}/mail.
func mailPeer(path string) (string, bool) {
	rest, ok := strings.CutPrefix(path, "/v0/city/")
	if !ok {
		return "", false
	}
	peer, ok := strings.CutSuffix(rest, "/mail")
	return peer, ok && peer != "" && !strings.Contains(peer, "/")
}

// send takes one mail send: it reads the body gc's client writes, seals the
// mail as this city, posts it to the relay, and answers as gc's API answers
// a mail send. A mail it does not send gets the reason instead.
func (dr *door) send(w http.ResponseWriter, r *http.Request, peer string) {
	in, refusal := readMailSend(w, r, dr.sender.s.DoorNotify)
	if refusal == nil && !envelope.ValidCityID(peer) {
		refusal = &doorRefusal{status: http.StatusNotFound, reason: "not-a-peer", detail: clipped(peer) + " is not a peer of this city"}
	}
	if refusal != nil {
		dr.refuse(w, peer, *refusal)
		return
	}
	from := dr.senderName(in.From)
	var body string
	if in.Body != nil {
		body = *in.Body
	}
	ctx, cancel := context.WithTimeout(r.Context(), doorSendLimit)
	defer cancel()
	id, err := dr.sender.send(ctx, Outgoing{
		To: peer + "/" + in.To, From: from, Subject: in.Subject, Body: body,
		Notify: in.Notify != nil && *in.Notify,
	})
	if err != nil {
		dr.refuse(w, peer, sendRefusal(ctx, peer, err))
		return
	}
	dr.log.printf("door-sent id=%q to=%s", id, peer)
	// Leave Notified unset. The relay accepted the envelope, but only the
	// receiving city's policy can accept a turn after filing it.
	writeAnswer(w, http.StatusCreated, "application/json", genclient.MailSendResult{
		Id: id, From: dr.city + "/" + from, To: in.To, Subject: in.Subject, Body: body, CreatedAt: dr.now().UTC(),
	})
}

// senderName is the name the mail carries from the sender gc wrote: one
// leading name of this city removed, its gc name or its relay id, white space
// around what is left removed, and "human" when nothing is left. The relay
// label says which city sent the mail, so any other city's name written in
// front stays part of the sender's name and is never taken as a city.
func (dr *door) senderName(written *string) string {
	var name string
	if written != nil {
		name = strings.TrimSpace(*written)
	}
	for _, city := range []string{dr.gcCity, dr.city} {
		if rest, ok := strings.CutPrefix(name, city+"/"); ok {
			name = strings.TrimSpace(rest)
			break
		}
	}
	if name == "" {
		return "human"
	}
	return name
}

func (dr *door) refuse(w http.ResponseWriter, peer string, refusal doorRefusal) {
	dr.log.printf("door-refused status=%d reason=%s to=%q", refusal.status, refusal.reason, clipped(peer))
	writeProblem(w, refusal)
}

// clipped cuts what a caller wrote to the length a log line or a refusal
// carries of it.
func clipped(s string) string {
	if len(s) > maxLoggedPath {
		end := maxLoggedPath
		for end > 0 && !utf8.RuneStart(s[end]) {
			end--
		}
		return s[:end]
	}
	return s
}

// errAfterObject is a body with more than white space after its JSON object.
var errAfterObject = errors.New("bytes after the JSON object")

// bodyReader keeps the first error reading the body met, other than its end,
// so a read cut by a timeout or a reset is told from a body that does not
// parse.
type bodyReader struct {
	r   io.Reader
	err error
}

func (b *bodyReader) Read(p []byte) (int, error) {
	n, err := b.r.Read(p)
	if err != nil && !errors.Is(err, io.EOF) && b.err == nil {
		b.err = err
	}
	return n, err
}

// readMailSend refuses notify before posting unless all receivers are ready.
// The single body.notify error lets gc retry once without the field.
func readMailSend(w http.ResponseWriter, r *http.Request, doorNotify bool) (genclient.MailSendInputBody, *doorRefusal) {
	var in genclient.MailSendInputBody
	body := &bodyReader{r: http.MaxBytesReader(w, r.Body, maxDoorBody)}
	dec := json.NewDecoder(body)
	dec.DisallowUnknownFields()
	object := &in
	err := dec.Decode(&object)
	if err == nil {
		if _, next := dec.Token(); !errors.Is(next, io.EOF) {
			err = errAfterObject
		}
	}
	var tooLarge *http.MaxBytesError
	var timeout net.Error
	var syntax *json.SyntaxError
	var mistyped *json.UnmarshalTypeError
	unprocessable := func(reason, detail, field string) *doorRefusal {
		return &doorRefusal{status: http.StatusUnprocessableEntity, reason: reason, detail: detail, field: field}
	}
	switch {
	case errors.As(body.err, &tooLarge):
		return in, unprocessable("too-large", fmt.Sprintf("the request is over %d bytes", maxDoorBody), "")
	case errors.As(body.err, &timeout) && timeout.Timeout():
		return in, &doorRefusal{status: http.StatusRequestTimeout, reason: "broken-read", detail: "the request body was not read in time"}
	case body.err != nil:
		return in, &doorRefusal{status: http.StatusBadRequest, reason: "broken-read", detail: "the request body could not be read"}
	case errors.Is(err, errAfterObject), errors.As(err, &syntax), errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF):
		return in, &doorRefusal{status: http.StatusBadRequest, reason: "not-json", detail: "the request body is not the JSON gc mail send writes"}
	case object == nil, errors.As(err, &mistyped) && mistyped.Field == "":
		return in, unprocessable("mistyped", "the request body is not a JSON object, as gc mail send writes", "")
	case errors.As(err, &mistyped):
		return in, unprocessable("mistyped", "the field "+mistyped.Field+" is not what gc mail send writes", "")
	case err != nil:
		return in, unprocessable("unknown-field", "the request holds a field gc mail send does not write", "")
	case in.Notify != nil && !doorNotify:
		return in, unprocessable("notify", "turn requests are disabled on this door", "notify")
	case in.Rig != nil:
		return in, unprocessable("rig", "the door takes no rig field: a rig names a mailbox in this city, not in the peer city", "rig")
	case strings.TrimSpace(in.To) == "":
		return in, unprocessable("no-recipient", "the mail names no recipient", "")
	}
	return in, nil
}

// sendRefusal names why the sender did not send. A failure past the checks
// is the city's 500, with the reason in its detail, which gc prints.
func sendRefusal(ctx context.Context, peer string, err error) doorRefusal {
	switch {
	case errors.Is(err, errNotAPeer):
		return doorRefusal{status: http.StatusNotFound, reason: "not-a-peer", detail: peer + " is not a peer of this city"}
	case errors.Is(err, errUnfitMail):
		return doorRefusal{status: http.StatusUnprocessableEntity, reason: "unfit", detail: err.Error()}
	case errors.Is(err, envelope.ErrSize):
		return doorRefusal{
			status: http.StatusUnprocessableEntity, reason: "too-large",
			detail: fmt.Sprintf("the mail is over the relay's limit of %d KiB", envelope.MaxMailSize>>10),
		}
	case errors.Is(err, errUnconfirmed):
		return doorRefusal{status: http.StatusInternalServerError, reason: "unconfirmed", detail: err.Error()}
	case ctx.Err() != nil:
		return doorRefusal{status: http.StatusInternalServerError, reason: "stopped", detail: "the mail was not sent: the door stopped waiting for the relay"}
	}
	return doorRefusal{status: http.StatusInternalServerError, reason: "not-sent", detail: "the mail was not sent: " + err.Error()}
}

// writeProblem answers a refusal as gc's API does, as a problem document.
// A refused field is named the way gc's client reads it.
func writeProblem(w http.ResponseWriter, refusal doorRefusal) {
	title := http.StatusText(refusal.status)
	status := int64(refusal.status)
	problem := genclient.ErrorModel{Title: &title, Status: &status, Detail: &refusal.detail}
	if refusal.field != "" {
		location, message := "body."+refusal.field, "unexpected property"
		problem.Errors = &[]genclient.ErrorDetail{{Location: &location, Message: &message}}
	}
	writeAnswer(w, refusal.status, "application/problem+json", problem)
}

func writeAnswer(w http.ResponseWriter, status int, contentType string, v any) {
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
