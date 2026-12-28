package envelope

import (
	"crypto/ed25519"
	"encoding/binary"
	"errors"
	"slices"
	"time"
)

// LayoutRecordVersion identifies the encoding of a layout record.
const LayoutRecordVersion = 1

// LayoutMail names the mail layout of Version 1, which every agent reads. It
// says nothing about turn requests, which not every such agent reads; they
// can get a name of their own.
const LayoutMail = "mail-v1"

// MaxLayoutMailSize is the largest envelope in bytes that ParseEnvelope takes
// whatever its label. MaxEnvelopeSize is larger only by the room for the
// longest label, which a longer seal cannot use.
const MaxLayoutMailSize = maxPlainMailSize + sealOverhead

const (
	layoutContext  = "gc-mail-relay.v1/layouts\x00"
	maxLayouts     = 16
	maxLayoutName  = 32
	maxRecordLife  = 24 * time.Hour
	maxRecordAhead = 5 * time.Minute
)

// MaxLayoutRecordSize bounds a serialized layout record.
const MaxLayoutRecordSize = 1 + 2 + maxCityID + 8 + 8 + 4 + 1 + maxLayouts*(2+maxLayoutName) + ed25519.SignatureSize

// ErrStaleLayouts indicates rollback or conflicting records for the same time.
var ErrStaleLayouts = errors.New("relay layout record superseded or conflicting")

// LayoutRecord is a city's signed word on the mail layouts its agent reads.
// It lives for a short time, so a city that stops saying so is soon taken at
// what every agent reads. Issued and Expires are Unix timestamps in seconds.
// MaxEnvelope is the largest envelope in bytes the agent reads. Layouts are
// short lowercase words in ascending order; a reader keeps the names it does
// not know and ignores them.
type LayoutRecord struct {
	Version         byte
	City            string
	Issued, Expires int64
	MaxEnvelope     uint32
	Layouts         []string
	Signature       [ed25519.SignatureSize]byte
}

func validLayout(name string) bool {
	if len(name) == 0 || len(name) > maxLayoutName || name[0] < 'a' || name[0] > 'z' {
		return false
	}
	for i := range len(name) {
		c := name[i]
		if c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-' {
			continue
		}
		return false
	}
	return true
}

func (r LayoutRecord) bytes() ([]byte, error) {
	if !ValidCityID(r.City) {
		return nil, ErrAddress
	}
	life := int64(maxRecordLife / time.Second)
	if r.Version != LayoutRecordVersion || r.Issued < 0 || r.Expires <= r.Issued || r.Expires-r.Issued > life || len(r.Layouts) > maxLayouts {
		return nil, ErrFormat
	}
	b := appendShort([]byte{r.Version}, r.City)
	b = binary.BigEndian.AppendUint64(b, uint64(r.Issued))
	b = binary.BigEndian.AppendUint64(b, uint64(r.Expires))
	b = binary.BigEndian.AppendUint32(b, r.MaxEnvelope)
	b = append(b, byte(len(r.Layouts)))
	last := ""
	for _, name := range r.Layouts {
		// Ascending names give one set one encoding and leave no name twice.
		if !validLayout(name) || name <= last {
			return nil, ErrFormat
		}
		b = appendShort(b, name)
		last = name
	}
	return b, nil
}

// SignLayoutRecord signs a record under a context of its own, so it never
// passes as a key statement, a mail or a grant. The names may come in any order.
func SignLayoutRecord(city string, issued, expires int64, maxEnvelope uint32, layouts []string, signer ed25519.PrivateKey) (LayoutRecord, error) {
	r := LayoutRecord{Version: LayoutRecordVersion, City: city, Issued: issued, Expires: expires, MaxEnvelope: maxEnvelope, Layouts: slices.Sorted(slices.Values(layouts))}
	b, err := r.bytes()
	if err != nil {
		return LayoutRecord{}, err
	}
	if len(signer) != ed25519.PrivateKeySize {
		return LayoutRecord{}, ErrKey
	}
	copy(r.Signature[:], ed25519.Sign(signer, append([]byte(layoutContext), b...)))
	return r, nil
}

// Verify checks the record against the city and signing key from a trusted source.
func (r LayoutRecord) Verify(city string, signer ed25519.PublicKey) error {
	b, err := r.bytes()
	if err != nil {
		return err
	}
	if r.City != city {
		return ErrAddress
	}
	if len(signer) != ed25519.PublicKeySize || !ed25519.Verify(signer, append([]byte(layoutContext), b...), r.Signature[:]) {
		return ErrSignature
	}
	return nil
}

// Live reports whether the record counts at now: it has not run out, and it
// was not issued further ahead than a mail may be sent.
func (r LayoutRecord) Live(now time.Time) bool {
	return now.Unix() < r.Expires && r.Issued <= now.Add(maxRecordAhead).Unix()
}

// Reads reports whether the record names a layout for envelopes up to size bytes.
func (r LayoutRecord) Reads(layout string, size int) bool {
	return size >= 0 && uint64(size) <= uint64(r.MaxEnvelope) && slices.Contains(r.Layouts, layout)
}

// CheckSuccessor compares two already verified records for the same city.
// An identical re-publication is accepted.
func (r LayoutRecord) CheckSuccessor(next LayoutRecord) error {
	if !ValidCityID(r.City) || r.City != next.City {
		return ErrAddress
	}
	if next.Issued < r.Issued || (next.Issued == r.Issued && next.Signature != r.Signature) {
		return ErrStaleLayouts
	}
	return nil
}

// MarshalBinary appends the Ed25519 signature to the record's fields.
func (r LayoutRecord) MarshalBinary() ([]byte, error) {
	b, err := r.bytes()
	if err != nil {
		return nil, err
	}
	return append(b, r.Signature[:]...), nil
}

// ParseLayoutRecord decodes a signed record. Verify it before using it.
func ParseLayoutRecord(data []byte) (LayoutRecord, error) {
	if len(data) == 0 || len(data) > MaxLayoutRecordSize || data[0] != LayoutRecordVersion {
		return LayoutRecord{}, ErrFormat
	}
	r := reader{b: data[1:]}
	rec := LayoutRecord{Version: data[0], City: r.short()}
	if r.err != nil || len(r.b) < 8+8+4+1 {
		return LayoutRecord{}, ErrFormat
	}
	rec.Issued = int64(binary.BigEndian.Uint64(r.b))
	rec.Expires = int64(binary.BigEndian.Uint64(r.b[8:]))
	rec.MaxEnvelope = binary.BigEndian.Uint32(r.b[16:])
	count := int(r.b[20])
	r.b = r.b[21:]
	for range count {
		rec.Layouts = append(rec.Layouts, r.short())
	}
	if r.err != nil || len(r.b) != ed25519.SignatureSize {
		return LayoutRecord{}, ErrFormat
	}
	copy(rec.Signature[:], r.b)
	if _, err := rec.bytes(); err != nil {
		return LayoutRecord{}, err
	}
	return rec, nil
}
