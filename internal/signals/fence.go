package signals

import (
	"encoding/json"
	"regexp"
	"strconv"
	"strings"

	"github.com/mioxin/arb-info/internal/engine"
)

// canonicalEpoch is an ownership epoch as engines write it since stage 8.
// Every other epoch string, including the random hex epochs of earlier
// releases, reads as epoch 0.
var canonicalEpoch = regexp.MustCompile(`^[1-9][0-9]{0,14}$`)

// ParseEpoch returns the ownership epoch of an event or marker epoch
// field, 0 for a legacy or malformed one.
func ParseEpoch(s string) int64 {
	if !canonicalEpoch.MatchString(s) {
		return 0
	}
	v, _ := strconv.ParseInt(s, 10, 64)
	return v
}

// EpisodeEpoch is the ownership epoch at the head of an episode ID
// (<epoch>.<partition>.<preset>.<size>-...), 0 for a legacy one.
func EpisodeEpoch(episodeID string) int64 {
	head, _, _ := strings.Cut(episodeID, ".")
	return ParseEpoch(head)
}

// Fence is a consumer's decision on one message.
type Fence int

const (
	// FenceDrop discards the message (counted as epoch_fenced).
	FenceDrop Fence = iota
	// FenceApply applies a mutation of the current epoch.
	FenceApply
	// FenceRaise stores the marker's epoch and closes older episodes.
	FenceRaise
)

// FenceEpoch is the one epoch rule every lifecycle consumer applies
// (history, Redis and the in-memory projection). Only a marker creates or
// raises the stored epoch; a mutation is applied only under exactly the
// stored epoch, so a partition without one drops every mutation.
func FenceEpoch(stored int64, hasStored bool, epoch int64, isMarker bool) Fence {
	switch {
	case isMarker && (!hasStored || epoch >= stored):
		return FenceRaise
	case isMarker:
		return FenceDrop
	case hasStored && epoch == stored:
		return FenceApply
	}
	return FenceDrop
}

// CloseWithdrawal builds the withdrawal a marker raise writes for an open
// episode of an older epoch, identically in every store: withdrawn at the
// marker's time, at the store's next revision, under the new epoch. The
// reason reuses market_unavailable, so clients see no new value.
func CloseWithdrawal(episodeID string, revision, atMS, expiresAtMS int64, epoch string) json.RawMessage {
	raw, _ := json.Marshal(engine.Withdrawal{
		Type: TypeWithdraw, Epoch: epoch, EpisodeID: episodeID, Revision: revision,
		WithdrawnAtMS: atMS, ExpiresAtMS: expiresAtMS, Reason: engine.ReasonMarketUnavailable,
	})
	return raw
}
