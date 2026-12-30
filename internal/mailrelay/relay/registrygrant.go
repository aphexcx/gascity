package relay

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"time"
)

// A signed read of the registry carries one grant: PAYLOAD.SIGNATURE, both
// unpadded base64url, PAYLOAD the JSON of registryClaims and SIGNATURE the
// relay's Ed25519 signature over PAYLOAD's bytes. The registry defines the
// form; testdata/list-grant-cases.json holds its signed cases.
const (
	registryGrantHeader = "X-City-Grant"
	// registryAudience is the grant's purpose word: a read of the registry.
	registryAudience = "city-key-registry.v1"
	// registryReader names this relay to the registry, which checks its reads
	// with the public key it holds under this name.
	registryReader = "mail-relay"
	// registryGrantLife is how long after its signing a grant is good.
	registryGrantLife = 120 * time.Second
	// registryAheadLimit is how far ahead of its own clock the registry lets
	// a grant be signed.
	registryAheadLimit = 60 * time.Second
)

// registryClaims are a grant's claims, in the order they are written.
type registryClaims struct {
	Audience string `json:"aud"`
	Reader   string `json:"city"`
	Issued   int64  `json:"iat"`
	Expires  int64  `json:"exp"`
	ID       string `json:"jti"`
	Request  string `json:"req"`
}

// newRegistryClaims claims one GET of path, the address without its host and
// query, at the given time. Its ID is new, so each read needs claims of its own.
func newRegistryClaims(path string, now time.Time) registryClaims {
	var id [16]byte
	_, _ = rand.Read(id[:]) // crypto/rand never returns an error
	request := sha256.Sum256(fmt.Appendf(nil, "%s\n%s\n%x", http.MethodGet, path, sha256.Sum256(nil)))
	return registryClaims{
		Audience: registryAudience,
		Reader:   registryReader,
		Issued:   now.Unix(),
		Expires:  now.Add(registryGrantLife).Unix(),
		ID:       base64.RawURLEncoding.EncodeToString(id[:]),
		Request:  fmt.Sprintf("%x", request),
	}
}

// sign returns the grant that carries these claims under key.
func (c registryClaims) sign(key ed25519.PrivateKey) (string, error) {
	payload, err := json.Marshal(c)
	if err != nil {
		return "", err
	}
	encode := base64.RawURLEncoding.EncodeToString
	return encode(payload) + "." + encode(ed25519.Sign(key, payload)), nil
}

// clockFault says how far the relay's clock is off when the registry's own
// date shows that it could not take a grant signed at the given time, and is
// empty otherwise. The date is the only sign of it in an answer.
func clockFault(signed time.Time, registryDate string) string {
	registry, err := http.ParseTime(registryDate)
	if err != nil {
		return ""
	}
	ahead := time.Duration(signed.Unix()-registry.Unix()) * time.Second
	switch {
	case ahead > registryAheadLimit:
		return fmt.Sprintf("; this relay's clock is %.0fs ahead of the registry's, and a signed read allows %.0fs", ahead.Seconds(), registryAheadLimit.Seconds())
	case -ahead >= registryGrantLife:
		return fmt.Sprintf("; this relay's clock is %.0fs behind the registry's, and a signed read allows less than %.0fs", -ahead.Seconds(), registryGrantLife.Seconds())
	}
	return ""
}

// ParseRegistryKey reads the private key that signs the relay's reads of the
// registry: the standard base64 of an Ed25519 key's 32-byte seed. A refusal
// never repeats the text.
func ParseRegistryKey(text string) (ed25519.PrivateKey, error) {
	// The base64 decoder skips line breaks, so the text must also be the
	// exact encoding of its bytes.
	seed, err := base64.StdEncoding.DecodeString(text)
	if err != nil || len(seed) != ed25519.SeedSize || base64.StdEncoding.EncodeToString(seed) != text {
		return nil, errors.New("not the standard base64 of a 32-byte Ed25519 seed")
	}
	return ed25519.NewKeyFromSeed(seed), nil
}
