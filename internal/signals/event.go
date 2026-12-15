// Package signals carries engine mutations over JetStream: subject and
// message-ID conventions, the SIGNALS stream configuration, a strict decoder
// shared by every durable consumer, and an acknowledged publisher that never
// blocks the engine.
package signals

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/mioxin/arb-info/internal/engine"
)

// Wire types and subject roots of the v1 lifecycle contract.
const (
	TypeUpsert   = "signal.upsert.v1"
	TypeWithdraw = "signal.withdraw.v1"
)

// maxCounter is the largest integer the v1 contracts allow on the wire.
const maxCounter = int64(9007199254740991)

// Event is one decoded lifecycle message. Exactly one of Upsert,
// Withdrawal and Marker is set; a marker has no episode or revision. Raw
// keeps the published bytes so consumers store and forward the exact
// payload.
type Event struct {
	Type       string
	Epoch      string
	EpisodeID  string
	Revision   int64
	Upsert     *engine.Upsert
	Withdrawal *engine.Withdrawal
	Marker     *Marker
	Raw        json.RawMessage
}

// Key is the system-wide identity of the event.
func (e Event) Key() string { return MsgID(e.EpisodeID, e.Revision) }

// MsgID is the JetStream deduplication ID of one episode revision.
func MsgID(episodeID string, revision int64) string {
	return episodeID + "/" + strconv.FormatInt(revision, 10)
}

// Partition maps a canonical asset ID onto one NATS subject token. Every
// byte outside [A-Za-z0-9_-] becomes '_', so the token can never contain
// subject separators or wildcards.
func Partition(assetID string) (string, error) {
	if assetID == "" {
		return "", errors.New("signals: empty asset id")
	}
	var b strings.Builder
	b.Grow(len(assetID))
	for i := 0; i < len(assetID); i++ {
		c := assetID[i]
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9', c == '_', c == '-':
			b.WriteByte(c)
		default:
			b.WriteByte('_')
		}
	}
	return b.String(), nil
}

// Subject returns the partitioned subject of a mutation type.
func Subject(eventType, partition string) string {
	return eventType + "." + partition
}

// Encode serializes an engine mutation and returns its type, episode and
// revision for addressing.
func Encode(m engine.Mutation) (data []byte, eventType, episodeID string, revision int64, err error) {
	switch v := m.(type) {
	case engine.Upsert:
		eventType, episodeID, revision = TypeUpsert, v.Signal.EpisodeID, v.Signal.Revision
	case engine.Withdrawal:
		eventType, episodeID, revision = TypeWithdraw, v.EpisodeID, v.Revision
	default:
		return nil, "", "", 0, fmt.Errorf("signals: unsupported mutation %T", m)
	}
	data, err = json.Marshal(m)
	if err != nil {
		return nil, "", "", 0, fmt.Errorf("signals: encode %s: %w", eventType, err)
	}
	return data, eventType, episodeID, revision, nil
}

// Decode parses one published mutation. It rejects unknown types and
// events without the identity fields consumers fence on.
func Decode(data []byte) (Event, error) {
	var head struct {
		Type string `json:"type"`
	}
	if err := json.Unmarshal(data, &head); err != nil {
		return Event{}, fmt.Errorf("signals: decode type: %w", err)
	}
	ev := Event{Type: head.Type, Raw: append(json.RawMessage(nil), data...)}
	switch head.Type {
	case TypeUpsert:
		var u engine.Upsert
		if err := strictUnmarshal(data, &u); err != nil {
			return Event{}, fmt.Errorf("signals: decode upsert: %w", err)
		}
		ev.Epoch, ev.EpisodeID, ev.Revision, ev.Upsert = u.Epoch, u.Signal.EpisodeID, u.Signal.Revision, &u
	case TypeWithdraw:
		var w engine.Withdrawal
		if err := strictUnmarshal(data, &w); err != nil {
			return Event{}, fmt.Errorf("signals: decode withdrawal: %w", err)
		}
		ev.Epoch, ev.EpisodeID, ev.Revision, ev.Withdrawal = w.Epoch, w.EpisodeID, w.Revision, &w
	case TypeEpoch:
		var m Marker
		if err := strictUnmarshal(data, &m); err != nil {
			return Event{}, fmt.Errorf("signals: decode epoch marker: %w", err)
		}
		if m.Partition == "" || ParseEpoch(m.Epoch) == 0 || m.AtMS <= 0 || m.AtMS > maxCounter {
			return Event{}, fmt.Errorf("signals: invalid epoch marker %+v", m)
		}
		ev.Epoch, ev.Marker = m.Epoch, &m
		return ev, nil
	default:
		return Event{}, fmt.Errorf("signals: unsupported event type %q", head.Type)
	}
	switch {
	case ev.Epoch == "":
		return Event{}, errors.New("signals: event without epoch")
	case ev.EpisodeID == "":
		return Event{}, errors.New("signals: event without episode_id")
	case ev.Revision < 1 || ev.Revision > maxCounter:
		return Event{}, fmt.Errorf("signals: revision %d outside the contract range", ev.Revision)
	}
	return ev, nil
}

// strictUnmarshal decodes exactly one JSON value. Unknown fields stay
// allowed: v1 producers may add optional fields.
func strictUnmarshal(data []byte, v any) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	if err := dec.Decode(v); err != nil {
		return err
	}
	if dec.More() {
		return errors.New("trailing data after event")
	}
	return nil
}
