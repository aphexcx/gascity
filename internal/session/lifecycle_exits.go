package session

import (
	"fmt"
	"log"
	"strconv"
	"strings"
	"time"
)

// Exit classification for dead sessions, extracted from the reconciler's
// stability/churn pair. Pure decision ladder over caller-gathered facts:
// the reconciler owns the drain tracker, provider screen peeks, store
// writes, and counters; this package owns lane precedence and the band
// arithmetic.
//
// Lanes, in order:
//
//  1. rate-limit: a crash candidate whose provider screen shows a rate-limit
//     message is quarantined without counting a crash.
//  2. rapid crash: a crash candidate that died inside the stability window.
//  3. churn band: a death that survived the stability window but did not
//     reach the productivity threshold (context-exhaustion death spiral).
//     Deaths at or past the productivity threshold clear the churn counter.
//
// The rapid-crash lanes intentionally ignore pending_create_claim and
// sleep_reason; the churn lane respects both. That asymmetry is inherited
// reconciler behavior: an expired-lease pending create must retry its wake
// (not accrue churn), while a genuine rapid crash counts even when a stale
// claim is still set.

// ScreenFact is the tri-state provider-screen fact. It is Unknown until the
// caller has peeked the session's terminal content for a rate-limit screen.
type ScreenFact int

// Provider-screen fact states.
const (
	ScreenUnknown ScreenFact = iota
	ScreenRateLimit
	ScreenOther
)

// ExitOutcome is the classification of one dead session on one tick.
type ExitOutcome int

const (
	// ExitNone means nothing to record for this session.
	ExitNone ExitOutcome = iota
	// ExitGatherScreen means supply ExitFacts.Screen and decide again.
	ExitGatherScreen
	// ExitRateLimitQuarantine means back the session off with a rate-limit
	// quarantine instead of counting a crash.
	ExitRateLimitQuarantine
	// ExitRapidCrash means record a wake failure and clear the wake stamp.
	ExitRapidCrash
	// ExitChurn means record a churn event and clear the wake stamp.
	ExitChurn
	// ExitProductiveDeath means the session died after doing useful work;
	// clear any accrued churn count and continue processing the session.
	ExitProductiveDeath
)

// ExitFacts are the inputs for classifying one dead session's exit.
type ExitFacts struct {
	// Alive short-circuits the ladder; live sessions are never classified.
	Alive bool
	// SubprocessProvider reports the city runs the subprocess session
	// provider, whose workers exit intentionally after a unit of work.
	SubprocessProvider bool
	// DrainPending reports an intentional drain is tracked for the session.
	DrainPending bool
	// PendingCreateClaim reports pending_create_claim=true on the bead.
	// Suppresses churn only; see the package comment for the asymmetry.
	PendingCreateClaim bool
	// PendingCreateStartInFlight reports the create lease is still live, so
	// the death is startup noise rather than a crash.
	PendingCreateStartInFlight bool
	// SleepReason is the bead's sleep_reason metadata. Deliberate reasons
	// suppress churn only.
	SleepReason string
	// LastWokeAt is the raw last_woke_at metadata (RFC3339). Empty or
	// unparseable values disable exit tracking entirely.
	LastWokeAt string
	// WokeBeforeControllerStart means this controller cannot measure the
	// run's lifetime because the elapsed time may include host downtime.
	WokeBeforeControllerStart bool
	// Now is the tick clock reading.
	Now time.Time
	// StabilityThreshold bounds the rapid-crash window; deaths inside it
	// count as wake failures.
	StabilityThreshold time.Duration
	// ProductivityThreshold bounds the churn band; deaths at or past it are
	// productive.
	ProductivityThreshold time.Duration
	// ScreenAvailable reports the caller can peek the provider screen.
	// Without it the rate-limit lane is skipped.
	ScreenAvailable bool
	// Screen is the provider-screen fact, gathered on demand.
	Screen ScreenFact
}

// DecideSessionExit classifies a dead session's exit. It performs no I/O;
// when the rate-limit lane needs the provider screen it returns
// ExitGatherScreen and the caller supplies the fact and decides again.
func DecideSessionExit(f ExitFacts) ExitOutcome {
	if f.Alive {
		return ExitNone
	}
	woke, wokeValid := parseWakeStamp(f.LastWokeAt)
	crashCandidate := !f.SubprocessProvider && !f.DrainPending && wokeValid &&
		!f.PendingCreateStartInFlight
	if crashCandidate && f.ScreenAvailable {
		switch f.Screen {
		case ScreenUnknown:
			return ExitGatherScreen
		case ScreenRateLimit:
			return ExitRateLimitQuarantine
		}
	}
	if f.WokeBeforeControllerStart {
		return ExitNone
	}
	if crashCandidate && f.Now.Sub(woke) < f.StabilityThreshold {
		return ExitRapidCrash
	}
	if f.PendingCreateClaim || f.SubprocessProvider || f.DrainPending ||
		IsDeliberateSleepReason(f.SleepReason) || !wokeValid {
		return ExitNone
	}
	elapsed := f.Now.Sub(woke)
	if elapsed < f.StabilityThreshold {
		return ExitNone
	}
	if elapsed >= f.ProductivityThreshold {
		return ExitProductiveDeath
	}
	return ExitChurn
}

func parseWakeStamp(raw string) (time.Time, bool) {
	if raw == "" {
		return time.Time{}, false
	}
	t, err := time.Parse(time.RFC3339, raw)
	if err != nil {
		return time.Time{}, false
	}
	return t, true
}

// ExitAccrual is the built write for one more crash or churn event plus the
// threshold verdict. Quarantined accruals carry the full quarantine patch;
// otherwise only the counter advances.
type ExitAccrual struct {
	Patch       MetadataPatch
	Quarantined bool
}

// WakeFailureAccrualPatch builds the write for one more rapid-crash wake
// failure on top of priorAttempts. Reaching maxAttempts quarantines the
// session until the given time with sleep reason "quarantine". The patch is
// metadata-only; unlike QuarantinePatch it does not move the state machine.
func WakeFailureAccrualPatch(priorAttempts, maxAttempts int, until time.Time) ExitAccrual {
	return exitAccrual("wake_attempts", priorAttempts+1, maxAttempts, string(SleepReasonQuarantine), until)
}

// ChurnAccrualPatch builds the write for one more churn cycle on top of
// priorCycles. Reaching maxCycles quarantines the session until the given
// time with sleep reason "context-churn".
func ChurnAccrualPatch(priorCycles, maxCycles int, until time.Time) ExitAccrual {
	return exitAccrual("churn_count", priorCycles+1, maxCycles, string(SleepReasonContextChurn), until)
}

func exitAccrual(counterKey string, next, threshold int, sleepReason string, until time.Time) ExitAccrual {
	count := strconv.Itoa(next)
	if next >= threshold {
		return ExitAccrual{
			Quarantined: true,
			Patch: MetadataPatch{
				counterKey:          count,
				"quarantined_until": until.UTC().Format(time.RFC3339),
				"sleep_reason":      sleepReason,
			},
		}
	}
	return ExitAccrual{Patch: MetadataPatch{counterKey: count}}
}

// FailedResumesMetadataKey is the session metadata key behind Info.FailedResumes.
const FailedResumesMetadataKey = "failed_resumes"

// GivenUpConversationsMetadataKey is the session metadata key behind
// Info.GivenUpConversations. Lines are added to it. Only the write that puts a
// conversation back takes away a line, the one that the same start had added.
const GivenUpConversationsMetadataKey = "given_up_conversations"

// ConversationResetPatch clears the runtime conversation binding so the next
// wake starts a fresh conversation. Wake failures also clear
// started_config_hash so the next start runs as a first start instead of
// resuming a conversation that no longer exists; churn keeps the hash.
func ConversationResetPatch(clearStartedConfigHash bool) MetadataPatch {
	patch := MetadataPatch{
		"session_key":                "",
		"continuation_reset_pending": "true",
	}
	if clearStartedConfigHash {
		patch["started_config_hash"] = ""
		// Priming markers share started_config_hash's lifetime (S19 Stage 2): a
		// wake failure re-primes; a churn keeps the hash and its markers.
		clearPrimingMarkers(patch)
	}
	return patch
}

// MaxFailedResumes is how many starts in a row may end at once on a configured
// named session's stored conversation before gc gives the conversation up.
const MaxFailedResumes = 3

// FailedResumes returns how many starts in a row ended at once on the
// conversation the session has now.
func FailedResumes(info Info) int {
	count, found := strings.CutPrefix(info.FailedResumes, info.SessionKey+":")
	if !found || info.SessionKey == "" {
		return 0
	}
	n, _ := strconv.Atoi(count)
	return n
}

// FailedResumesPatch stores how many starts in a row ended on the conversation
// the session has now.
func FailedResumesPatch(info Info, failed int) MetadataPatch {
	return MetadataPatch{FailedResumesMetadataKey: info.SessionKey + ":" + strconv.Itoa(failed)}
}

// GiveUpConversationPatch drops the session's conversation although its file
// lies on disk. The same write adds the old key to given_up_conversations.
func GiveUpConversationPatch(info Info, now time.Time) MetadataPatch {
	patch := ConversationResetPatch(true)
	patch[FailedResumesMetadataKey] = ""
	line := fmt.Sprintf("%s session_key=%q started_config_hash=%q", now.UTC().Format(time.RFC3339), info.SessionKey, info.StartedConfigHash)
	patch[GivenUpConversationsMetadataKey] = strings.TrimPrefix(info.GivenUpConversations+"\n"+line, "\n")
	return patch
}

// LogDroppedConversation writes the line for a conversation that a start could
// not take up: how many starts in a row had failed on it, and which rule spoke.
func LogDroppedConversation(name string, failed int, rule, key string) {
	log.Printf("session: dropped the conversation of %s: %s (failed starts in a row: %d, old=%s)", name, rule, failed, key)
}

// ConversationFileGone is the rule in LogDroppedConversation for a conversation
// whose file gc does not find where the provider keeps it.
const ConversationFileGone = "its file is not there or not readable"

// RateLimitQuarantinePatch backs a session off a provider rate-limit screen
// until the given time without counting a crash or resetting its
// conversation metadata.
func RateLimitQuarantinePatch(until time.Time) MetadataPatch {
	return MetadataPatch{
		"state":                     string(StateAsleep),
		"quarantined_until":         until.UTC().Format(time.RFC3339),
		"sleep_reason":              string(SleepReasonRateLimit),
		"last_woke_at":              "",
		"pending_create_claim":      "",
		"pending_create_started_at": "",
	}
}
