package signals

import (
	"encoding/json"
	"fmt"
	"strconv"
)

// TypeEpoch is the ownership-epoch marker an engine publishes before the
// first mutation of a partition it acquired, and again on every refresh
// (docs/decisions/partitions.md). It is an internal message: clients never
// receive it.
const TypeEpoch = "signal.epoch.v1"

// Marker announces that a partition's mutations now carry Epoch. AtMS is
// the engine time of the announcement; consumers close older-epoch
// episodes at that time.
type Marker struct {
	Type      string `json:"type"`
	Partition string `json:"partition"`
	Epoch     string `json:"epoch"`
	AtMS      int64  `json:"at_ms"`
}

// NewMarker builds the marker of a partition's ownership epoch.
func NewMarker(partition string, epoch, atMS int64) Marker {
	return Marker{Type: TypeEpoch, Partition: partition, Epoch: FormatEpoch(epoch), AtMS: atMS}
}

// FormatEpoch writes an ownership epoch in its canonical decimal form, as
// mutations carry it in their epoch field.
func FormatEpoch(epoch int64) string { return strconv.FormatInt(epoch, 10) }

// Encode returns the marker's subject, message ID and payload. The message
// ID deduplicates a retried publish of the same announcement.
func (m Marker) Encode() (subject, msgID string, data []byte, err error) {
	if m.Type != TypeEpoch || m.Partition == "" || m.Epoch == "" || m.AtMS <= 0 || m.AtMS > maxCounter {
		return "", "", nil, fmt.Errorf("signals: invalid epoch marker %+v", m)
	}
	data, err = json.Marshal(m)
	if err != nil {
		return "", "", nil, err
	}
	msgID = "epoch/" + m.Partition + "/" + m.Epoch + "/" + strconv.FormatInt(m.AtMS, 10)
	return Subject(TypeEpoch, m.Partition), msgID, data, nil
}
