package mail //nolint:revive // internal package, always imported qualified

import (
	"errors"
	"strings"
)

// A delivery is a mail a registered city's key delivered through a city's
// hardened listener. The listener, not the caller, writes its sender: the id of
// the key it verified, a slash, and the name the delivery wrote. A delivery is
// never bound to a session of the receiving city.

// DeliveredKeyIDMetadataKey stores, on a delivered message, the id of the key
// that delivered it, as the listener verified it. A message without it was not
// delivered by a registered city's key.
const DeliveredKeyIDMetadataKey = "mail.delivered_key_id"

// deliveredSenderDefaultName is the name a delivered sender takes when the
// delivery writes none: the word gc's remote sender uses when it has no
// identity of its own.
const deliveredSenderDefaultName = "human"

// ErrDeliveryKeyID is returned for a key id that cannot head a delivered
// sender: an empty one, or one that holds a slash.
var ErrDeliveryKeyID = errors.New("mail delivery: key id is empty or holds a slash")

// DeliveredSender returns the sender a city stores for a mail delivered under
// the verified key keyID, where written is the sender the delivery wrote. The
// result is keyID/NAME. NAME is written with its surrounding white space
// removed and then one leading "keyID/" removed; when nothing but white space
// is left, NAME is "human". The text before the first slash of the result is
// therefore always keyID, and the rest is never empty.
func DeliveredSender(keyID, written string) (string, error) {
	if err := checkDeliveryKeyID(keyID); err != nil {
		return "", err
	}
	name := strings.TrimPrefix(strings.TrimSpace(written), keyID+"/")
	if strings.TrimSpace(name) == "" {
		name = deliveredSenderDefaultName
	}
	return keyID + "/" + name, nil
}

// DeliveryFilingKey returns the key a delivery under keyID is filed under when
// its caller sent idempotencyKey: keyID/idempotencyKey. A key id holds no
// slash, so the text before the first slash is the key id and no two pairs of
// key id and Idempotency-Key share a filing key. A [DeliveryProvider] keeps
// these filings apart from the ones [FilingProvider] makes.
func DeliveryFilingKey(keyID, idempotencyKey string) (string, error) {
	if err := checkDeliveryKeyID(keyID); err != nil {
		return "", err
	}
	if idempotencyKey == "" {
		return "", errors.New("mail delivery: filing needs an Idempotency-Key")
	}
	return keyID + "/" + idempotencyKey, nil
}

func checkDeliveryKeyID(keyID string) error {
	if keyID == "" || strings.Contains(keyID, "/") {
		return ErrDeliveryKeyID
	}
	return nil
}

// Delivery is a mail a registered city's key delivered.
type Delivery struct {
	// KeyID is the id of the key the listener verified.
	KeyID string
	// From is the sender the delivery wrote. The stored sender is
	// DeliveredSender(KeyID, From).
	From    string
	To      string
	Subject string
	Body    string
	// FilingKey, from [DeliveryFilingKey], and BodyHash file a delivery sent
	// with an Idempotency-Key. Both are empty for a delivery sent without one.
	FilingKey string
	BodyHash  string
}

// DeliveryProvider is an optional [Provider] capability: storing a mail a
// registered city's key delivered.
//
// Deliver stores the message with the sender DeliveredSender(d.KeyID, d.From)
// and records d.KeyID under [DeliveredKeyIDMetadataKey]. It never resolves the
// sender against the city's sessions and never binds the message to a local
// session. It requires a recipient and a subject.
//
// LookupDelivery returns the delivery filed under filingKey, including after
// archive, and [ErrFilingMismatch] when that filing was made with another
// request body. It never returns a message filed by
// [FilingProvider.SendFiling], and [FilingProvider.LookupFiling] never returns
// a delivery. The caller serializes lookup and creation across API processes
// serving the city.
type DeliveryProvider interface {
	Deliver(d Delivery) (Message, error)
	LookupDelivery(filingKey, bodyHash string) (Message, bool, error)
}
