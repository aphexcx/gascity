package relay

import (
	"bytes"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"
)

// The file of signed reads, which the registry's own repository holds byte
// for byte. Its sum is pinned in both: a change is made in both or in none.
const (
	registryCasesFile = "testdata/list-grant-cases.json"
	registryCasesSum  = "246ec33d69339e47f051c18b3016f3c05b2096ea878cb1783d67f1fa98e9b4e2"
)

type registryCases struct {
	Aud     string   `json:"aud"`
	Readers []string `json:"readers"` // whose keys the registry knows
	Keys    map[string]struct {
		SeedHex      string `json:"seed_hex"`
		PublicBase64 string `json:"public_base64"`
	} `json:"keys"`
	Cases []struct {
		Name    string `json:"name"`
		Request struct {
			Method  string   `json:"method"`
			Path    string   `json:"path"`
			Grants  []string `json:"grants"`
			Signer  string   `json:"signer"`
			Payload string   `json:"payload"`
		} `json:"request"`
		Registry struct {
			NowMS     int64    `json:"now_ms"`
			SpentJTIs []string `json:"spent_jtis"`
		} `json:"registry"`
		Expect string `json:"expect"`
	} `json:"cases"`
}

func readRegistryCases(t *testing.T) registryCases {
	t.Helper()
	data, err := os.ReadFile(registryCasesFile)
	if err != nil {
		t.Fatal(err)
	}
	if sum := fmt.Sprintf("%x", sha256.Sum256(data)); sum != registryCasesSum {
		t.Fatalf("%s has sha256 %s, want %s", registryCasesFile, sum, registryCasesSum)
	}
	var file registryCases
	if err := json.Unmarshal(data, &file); err != nil {
		t.Fatal(err)
	}
	if len(file.Cases) == 0 || len(file.Readers) == 0 {
		t.Fatal("the shared file holds no case or names no reader")
	}
	return file
}

// testReaderKey is the test key the shared file gives the relay.
func testReaderKey(t *testing.T) ed25519.PrivateKey {
	t.Helper()
	seed, err := hex.DecodeString(readRegistryCases(t).Keys["mail-relay"].SeedHex)
	if err != nil || len(seed) != ed25519.SeedSize {
		t.Fatalf("the shared file's test seed is not 32 bytes of hex: %v", err)
	}
	return ed25519.NewKeyFromSeed(seed)
}

// registryDoor judges a signed read as the registry does.
// TestRegistryDoorJudgesTheSharedCases holds it to the shared cases, so a read
// it takes is one the registry takes.
type registryDoor struct {
	readers map[string]ed25519.PublicKey
	spent   []string
	taken   int
}

func newRegistryDoor(key ed25519.PrivateKey) *registryDoor {
	return &registryDoor{readers: map[string]ed25519.PublicKey{"mail-relay": key.Public().(ed25519.PublicKey)}}
}

// takes reports whether the registry answers this read with its list.
func (d *registryDoor) takes(method, path string, grants []string, now time.Time) bool {
	if len(grants) != 1 {
		return false
	}
	canonical := func(part string) []byte {
		data, err := base64.RawURLEncoding.DecodeString(part)
		if err != nil || base64.RawURLEncoding.EncodeToString(data) != part {
			return nil
		}
		return data
	}
	first, second, _ := strings.Cut(grants[0], ".")
	payload, signature := canonical(first), canonical(second)
	var claims struct {
		Aud, City *string
		IAT, Exp  *int64
		JTI, Req  *string
	}
	fields := json.NewDecoder(bytes.NewReader(payload))
	fields.DisallowUnknownFields()
	if fields.Decode(&claims) != nil || claims.Aud == nil || claims.City == nil || claims.IAT == nil || claims.Exp == nil || claims.JTI == nil || claims.Req == nil {
		return false
	}
	key, known := d.readers[*claims.City]
	ahead := time.Unix(*claims.IAT, 0).Sub(now)
	binding := sha256.Sum256(fmt.Appendf(nil, "%s\n%s\n%x", method, path, sha256.Sum256(nil)))
	if !known || !ed25519.Verify(key, payload, signature) ||
		*claims.Aud != "city-key-registry.v1" ||
		ahead > time.Minute || ahead < -5*time.Minute ||
		!time.Unix(*claims.Exp, 0).After(now) || *claims.Exp-*claims.IAT > 300 ||
		!regexp.MustCompile(`^[A-Za-z0-9_-]{22}$`).MatchString(*claims.JTI) ||
		*claims.Req != hex.EncodeToString(binding[:]) ||
		slices.Contains(d.spent, *claims.JTI) {
		return false
	}
	d.spent = append(d.spent, *claims.JTI)
	d.taken++
	return true
}

// guard puts door before the stand-in's list. The registry's clock is off
// from the real one by off, and it dates each answer by it.
func (s *standIn) guard(door *registryDoor, off time.Duration, body string) {
	s.signed = true
	s.set(func(w http.ResponseWriter, r *http.Request) {
		now := time.Now().Add(off)
		w.Header().Set("Date", now.UTC().Format(http.TimeFormat))
		if !door.takes(r.Method, r.URL.EscapedPath(), r.Header.Values("X-City-Grant"), now) {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = io.WriteString(w, `{"error":"refused"}`)
			return
		}
		_, _ = io.WriteString(w, body)
	})
}

// signedFixture opens a relay that holds the shared file's test key, against a
// registry that checks each read's grant and lists beta.
func signedFixture(t *testing.T) (*fixture, *standIn, *registryDoor) {
	t.Helper()
	f := relayFixture(t, "hub", "alpha")
	reg, door := newStandIn(t), newRegistryDoor(testReaderKey(t))
	reg.guard(door, 0, list(f.entry("beta", "beta")))
	f.cfg.RegistryURL = registryAddress
	f.cfg.RegistryKey = testReaderKey(t)
	f.cfg.RegistryTransport = reg
	f.open()
	return f, reg, door
}

// noPrivateKey fails if text carries key's private half in any usual form.
func noPrivateKey(t *testing.T, text string, key ed25519.PrivateKey) {
	t.Helper()
	for _, secret := range [][]byte{key.Seed(), key} {
		for _, form := range []string{
			string(secret), hex.EncodeToString(secret), base64.RawStdEncoding.EncodeToString(secret),
			base64.RawURLEncoding.EncodeToString(secret), fmt.Sprintf("%d", secret),
		} {
			if strings.Contains(text, form) {
				t.Fatal("the text carries the private key")
			}
		}
	}
}

func TestRegistryDoorJudgesTheSharedCases(t *testing.T) {
	file := readRegistryCases(t)
	for _, tc := range file.Cases {
		t.Run(tc.Name, func(t *testing.T) {
			door := &registryDoor{readers: make(map[string]ed25519.PublicKey), spent: tc.Registry.SpentJTIs}
			for _, name := range file.Readers {
				public, err := base64.StdEncoding.DecodeString(file.Keys[name].PublicBase64)
				if err != nil {
					t.Fatal(err)
				}
				door.readers[name] = public
			}
			if tc.Expect != "read" && tc.Expect != "refused" {
				t.Fatalf("the shared file expects %q", tc.Expect)
			}
			took := door.takes(tc.Request.Method, tc.Request.Path, tc.Request.Grants, time.UnixMilli(tc.Registry.NowMS))
			if took != (tc.Expect == "read") {
				t.Fatalf("the test's registry takes the read: %v, the shared file expects %q", took, tc.Expect)
			}
		})
	}
}

// The relay signs a good shared case again to the same bytes, and writes the
// same claims for the same path and second, all but the fresh id.
func TestRegistryGrantMatchesTheSharedCases(t *testing.T) {
	file := readRegistryCases(t)
	if file.Aud != registryAudience {
		t.Fatalf("the shared file's purpose word is %q, the relay's %q", file.Aud, registryAudience)
	}
	key := testReaderKey(t)
	signed, written := 0, 0
	for _, tc := range file.Cases {
		if tc.Expect != "read" || tc.Request.Signer != registryReader {
			continue
		}
		var claims registryClaims
		if err := json.Unmarshal([]byte(tc.Request.Payload), &claims); err != nil {
			t.Fatal(err)
		}
		if payload, err := json.Marshal(claims); err != nil || string(payload) != tc.Request.Payload {
			continue // another spelling of the claims, which the relay never writes
		}
		grant, err := claims.sign(key)
		if err != nil || grant != tc.Request.Grants[0] {
			t.Errorf("%s: signed again as %q (%v), want %q", tc.Name, grant, err, tc.Request.Grants[0])
		}
		signed++
		if claims.Expires-claims.Issued != int64(registryGrantLife/time.Second) {
			continue // a life the relay never writes
		}
		own := newRegistryClaims(tc.Request.Path, time.Unix(claims.Issued, 999_999_999))
		if len(own.ID) != 22 || own.ID == claims.ID {
			t.Errorf("%s: id %q is not a fresh one of 22 characters", tc.Name, own.ID)
		}
		own.ID = claims.ID
		if own != claims {
			t.Errorf("%s: the relay claims %+v, want %+v", tc.Name, own, claims)
		}
		written++
	}
	if signed < 3 || written < 2 {
		t.Fatalf("the shared file gave %d reads to sign again and %d to write, want at least 3 and 2", signed, written)
	}
}

func TestEveryRegistryReadIsSignedAnew(t *testing.T) {
	f, reg, door := signedFixture(t)
	key := testReaderKey(t)
	start, rest, _ := strings.Cut(f.logFrom(0), "\n")
	oneLine(t, start+"\n", "registry reads signed reader=mail-relay public_key="+publicKey(key))
	oneLine(t, rest, "registry copy good entries=1 pinned=0 added=1 removed=0 changed=0")
	f.readSigned("beta", "beta", 200)
	reg.guard(door, 0, list(f.entry("beta", "beta"), f.entry("gamma", "alpha")))
	oneLine(t, f.tickLog(), "registry copy good entries=2 pinned=0 added=1 removed=0 changed=0")
	oneLine(t, f.tickLog(), "registry copy good entries=2 pinned=0 added=0 removed=0 changed=0")
	if door.taken != 3 || reg.total() != 3 {
		t.Fatalf("the registry took %d of %d reads, want 3 of 3", door.taken, reg.total())
	}
	noPrivateKey(t, f.logFrom(0), key)
}

func TestWithoutARegistryKeyReadsAreNotSigned(t *testing.T) {
	// The stand-in of an unsigned relay fails the test on a grant header.
	f, reg := registryFixture(t, nil)
	tick(t, f.server, 2)
	if got := strings.Count(f.logFrom(0), "registry reads "); got != 1 || !strings.Contains(f.logFrom(0), "registry reads not signed: no registry key is set\n") {
		t.Fatalf("want one line that says the reads are not signed, got %q", f.logFrom(0))
	}
	if reg.total() != 3 {
		t.Fatalf("the relay read %d times, want 3", reg.total())
	}

	// Nothing is said of a clock to a reader that signs nothing.
	reg.set(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Date", time.Now().Add(-time.Hour).UTC().Format(http.TimeFormat))
		w.WriteHeader(http.StatusUnauthorized)
	})
	oneLine(t, f.tickLog(), `registry copy bad entries=0 kept=1 reason="status 401"`)
}

func TestRefusedRegistryKeyKeepsTheLastCopy(t *testing.T) {
	f, reg, door := signedFixture(t)
	before := f.keysInForce()
	other := newRegistryDoor(f.sign["alpha"])
	reg.guard(other, 0, list(f.entry("gamma", "alpha")))
	for range 2 {
		oneLine(t, f.tickLog(), `registry copy bad entries=0 kept=1 reason="status 401"`)
	}
	if after := f.keysInForce(); fmt.Sprint(before) != fmt.Sprint(after) || before["beta"] == "" {
		t.Fatalf("a refused read changed the key set: before %v, after %v", before, after)
	}
	f.readSigned("beta", "beta", 200)

	reg.guard(door, 0, list(f.entry("gamma", "alpha")))
	oneLine(t, f.tickLog(), "registry copy good entries=1 pinned=0 added=1 removed=1 changed=0")
	f.readSigned("beta", "beta", 401)
}

func TestClockOffIsNamedInTheLog(t *testing.T) {
	for _, tc := range []struct {
		name string
		off  time.Duration // the registry's clock against the relay's
		want string        // leaves room for a slow run between the two clocks' reads
	}{
		{"relay ahead", -90 * time.Second, `reason="status 401; this relay's clock is (6[1-9]|[78][0-9]|90)s ahead of the registry's, and a signed read allows 60s"`},
		{"relay behind", 200 * time.Second, `reason="status 401; this relay's clock is 2[0-9][0-9]s behind the registry's, and a signed read allows less than 120s"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, reg, door := signedFixture(t)
			reg.guard(door, tc.off, list(f.entry("beta", "beta")))
			line := f.tickLog()
			oneLine(t, line, "registry copy bad entries=0 kept=1 ")
			if !regexp.MustCompile(tc.want).MatchString(line) {
				t.Fatalf("got %q, want %s", line, tc.want)
			}
			f.readSigned("beta", "beta", 200)
		})
	}
	t.Run("a clock the registry allows", func(t *testing.T) {
		f, reg, door := signedFixture(t)
		for _, off := range []time.Duration{-50 * time.Second, 100 * time.Second} {
			reg.guard(door, off, list(f.entry("beta", "beta")))
			oneLine(t, f.tickLog(), "registry copy good ")
			reg.guard(newRegistryDoor(f.sign["alpha"]), off, "")
			oneLine(t, f.tickLog(), `reason="status 401"`)
		}
	})
	t.Run("an answer without a readable date", func(t *testing.T) {
		f, reg, _ := signedFixture(t)
		for _, date := range []string{"", "yesterday"} {
			reg.set(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Date", date)
				w.WriteHeader(http.StatusUnauthorized)
			})
			oneLine(t, f.tickLog(), `reason="status 401"`)
		}
	})
}

// The relay names its clock for exactly the shared cases that the registry
// refuses for the time they were signed.
func TestClockFaultMatchesTheSharedCases(t *testing.T) {
	named := []string{}
	for _, tc := range readRegistryCases(t).Cases {
		var claims registryClaims
		if json.Unmarshal([]byte(tc.Request.Payload), &claims) != nil || claims.Expires-claims.Issued != int64(registryGrantLife/time.Second) {
			continue
		}
		date := time.UnixMilli(tc.Registry.NowMS).UTC().Format(http.TimeFormat)
		if clockFault(time.Unix(claims.Issued, 0), date) != "" {
			named = append(named, tc.Name)
		}
	}
	if want := []string{"refused-61-seconds-ahead", "refused-over"}; !slices.Equal(named, want) {
		t.Fatalf("the clock is named for %v, want %v", named, want)
	}

	// The last second before each limit, and the first past it.
	registry := time.Unix(1_798_646_400, 0)
	for signed, fault := range map[time.Duration]bool{60 * time.Second: false, 61 * time.Second: true, -119 * time.Second: false, -120 * time.Second: true} {
		if got := clockFault(registry.Add(signed), registry.UTC().Format(http.TimeFormat)); (got != "") != fault {
			t.Errorf("signed %v from the registry's clock: got %q, want a fault: %v", signed, got, fault)
		}
	}
}

func TestRegistryGrantIsForThePathAlone(t *testing.T) {
	for address, path := range map[string]string{
		"https://registry.test":                        "/",
		"https://registry.test/registry/keys":          "/registry/keys",
		"https://registry.test:8443/a%2Fb/c?x=1&y=%20": "/a%2Fb/c",
	} {
		t.Run(address, func(t *testing.T) {
			f := relayFixture(t, "hub", "alpha")
			reg, door := newStandIn(t), newRegistryDoor(testReaderKey(t))
			reg.signed = true
			reg.set(func(w http.ResponseWriter, r *http.Request) {
				if !door.takes("GET", path, r.Header.Values("X-City-Grant"), time.Now()) {
					w.WriteHeader(http.StatusUnauthorized)
				}
				_, _ = io.WriteString(w, list(f.entry("beta", "beta")))
			})
			f.cfg.RegistryURL, f.cfg.RegistryKey, f.cfg.RegistryTransport = address, testReaderKey(t), reg
			f.open()
			f.readSigned("beta", "beta", 200)
		})
	}
}

func TestParseRegistryKey(t *testing.T) {
	key := testReaderKey(t)
	seed := base64.StdEncoding.EncodeToString(key.Seed())
	got, err := ParseRegistryKey(seed)
	if err != nil || !got.Equal(key) {
		t.Fatalf("the seed's standard base64 is refused: %v", err)
	}
	dashes := bytes.Repeat([]byte{0xfb}, ed25519.SeedSize)
	for name, text := range map[string]string{
		"empty":            "",
		"not base64":       "not a key",
		"31 bytes":         base64.StdEncoding.EncodeToString(key.Seed()[:31]),
		"33 bytes":         base64.StdEncoding.EncodeToString(append(key.Seed(), 1)),
		"seed and public":  base64.StdEncoding.EncodeToString(key),
		"no padding":       strings.TrimRight(seed, "="),
		"the URL alphabet": base64.URLEncoding.EncodeToString(dashes),
		"a line break":     seed[:20] + "\n" + seed[20:],
		"hex":              hex.EncodeToString(key.Seed()),
	} {
		t.Run(name, func(t *testing.T) {
			got, err := ParseRegistryKey(text)
			if err == nil || got != nil {
				t.Fatal("taken as a key")
			}
			if text != "" && strings.Contains(err.Error(), text) {
				t.Fatal("the refusal repeats the value")
			}
		})
	}
}

func TestRelayRefusesARegistryKeyOfAnotherLength(t *testing.T) {
	f := relayFixture(t, "hub")
	f.cfg.RegistryURL = registryAddress
	f.cfg.RegistryTransport = newStandIn(t)
	f.cfg.RegistryKey = testReaderKey(t)[:ed25519.SeedSize]
	s, err := Open(f.cfg, &f.log)
	if err == nil {
		f.server = s
		t.Fatal("relay started with half a key")
	}
	if !strings.Contains(err.Error(), "registry key") {
		t.Fatalf("got %v, want a refusal of the registry key", err)
	}
	noPrivateKey(t, err.Error()+f.logFrom(0), testReaderKey(t))
}
