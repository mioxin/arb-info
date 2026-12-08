package book

import (
	"fmt"
	"sort"
)

// State is the JSON shape of the versioned book.state.v1 contract. An
// invalid state carries empty (never null) sides, the blocking reason, and
// the latest known source metadata; a ready state carries both sorted
// sides and the applied native sequence.
type State struct {
	Type           string            `json:"type"`
	Mode           string            `json:"mode"`
	Venue          string            `json:"venue"`
	Instrument     string            `json:"instrument"`
	BaseAssetID    string            `json:"base_asset_id"`
	QuoteAssetID   string            `json:"quote_asset_id"`
	CatalogVersion int64             `json:"catalog_version"`
	Epoch          string            `json:"epoch"`
	BookVersion    int64             `json:"book_version"`
	SourceSequence map[string]string `json:"source_sequence"`
	SourceTimeMS   *int64            `json:"source_time_ms"`
	ReceivedAtMS   int64             `json:"received_at_ms"`
	Quality        string            `json:"quality"`
	Bids           []Level           `json:"bids"`
	Asks           []Level           `json:"asks"`
	Reason         string            `json:"reason,omitempty"`
}

// eligible is the single structural rule shared by readiness and emission:
// a bridged book with both nonempty sides and a real exchange clock.
func (b *Book) eligible() bool {
	return b.invalidCause == "" && b.ready &&
		len(b.sides["bids"]) > 0 && len(b.sides["asks"]) > 0 && b.lastEventMS > 0
}

// Readiness reports whether calculations may consume the book at nowMS,
// using the shared eligibility rule and the inclusive freshness boundary:
// the book is fresh through exactly lastEventMS+MaxAgeMS.
func (b *Book) Readiness(nowMS int64) (bool, string) {
	switch {
	case b.invalidCause != "":
		return false, ReasonInvalidBook
	case !b.snapshotted || !b.ready:
		return false, ReasonSyncing
	case len(b.sides["bids"]) == 0 || len(b.sides["asks"]) == 0:
		return false, ReasonEmptySide
	case nowMS < b.lastEventMS:
		return false, ReasonFutureClock
	case nowMS-b.lastEventMS > b.cfg.MaxAgeMS:
		return false, ReasonStaleBook
	default:
		return true, ""
	}
}

// State emits the normalized book.state.v1 payload. Invalidation preserves
// the latest available source metadata per the contract; a stream that has
// not applied anything yet reports null source time and no sequence.
func (b *Book) State() State {
	st := State{
		Type:           "book.state.v1",
		Mode:           b.cfg.Mode,
		Venue:          b.cfg.Venue,
		Instrument:     b.cfg.Instrument,
		BaseAssetID:    b.cfg.BaseAssetID,
		QuoteAssetID:   b.cfg.QuoteAssetID,
		CatalogVersion: b.cfg.CatalogVersion,
		Epoch:          b.cfg.Epoch,
		BookVersion:    b.bookVersion,
		SourceSequence: map[string]string{},
		ReceivedAtMS:   b.lastReceivedMS,
		Bids:           []Level{},
		Asks:           []Level{},
	}
	if b.lastSeqKey != "" {
		st.SourceSequence[b.lastSeqKey] = fmt.Sprintf("%d", b.lastUpdateID)
	}
	if b.lastEventMS > 0 {
		sourceTime := b.lastEventMS
		st.SourceTimeMS = &sourceTime
	}
	if b.eligible() {
		st.Quality = QualityReady
		st.Bids = sortedLevels(b.sides["bids"], true)
		st.Asks = sortedLevels(b.sides["asks"], false)
		return st
	}
	st.Quality = QualityInvalid
	st.Reason = b.blockedReason()
	return st
}

func (b *Book) blockedReason() string {
	if b.invalidCause != "" {
		return b.invalidCause
	}
	if !b.snapshotted || !b.ready {
		return ReasonSyncing
	}
	return ReasonEmptySide
}

func sortedLevels(side map[string]Level, descending bool) []Level {
	keys := make([]string, 0, len(side))
	for k := range side {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		c := compareDec(keys[i], keys[j])
		if descending {
			return c > 0
		}
		return c < 0
	})
	out := make([]Level, 0, len(keys))
	for _, k := range keys {
		out = append(out, side[k])
	}
	return out
}
