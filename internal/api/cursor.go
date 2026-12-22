package api

import (
	"encoding/base64"
	"encoding/binary"
	"errors"
	"hash/crc32"
	"strings"
	"time"
	"unicode/utf8"
)

// historyCursor is the position of the last change of a history page: the
// next page starts strictly after it in (recorded_at, episode_id,
// revision) descending order.
type historyCursor struct {
	RecordedAt time.Time
	EpisodeID  string
	Revision   int64
}

// The token is base64url without padding over
//
//	version (1 byte) | recorded_at in Unix µs (8) | revision (8) | episode_id | CRC-32 (4)
//
// with big-endian integers. The checksum makes an edited token fail
// instead of silently moving the page. A token carries no authority: it
// only positions a page inside history the caller may read anyway.
const (
	cursorVersion    = 1
	cursorFixed      = 1 + 8 + 8 + 4
	maxCursorEpisode = 256
	// maxCursorToken bounds the token before it is decoded.
	maxCursorToken = (cursorFixed + maxCursorEpisode + 2) / 3 * 4
	maxRevision    = 1<<53 - 1
)

var (
	cursorEncoding = base64.RawURLEncoding.Strict()
	errCursor      = errors.New("malformed history token")
)

func (c historyCursor) encode() string {
	b := make([]byte, 0, cursorFixed+len(c.EpisodeID))
	b = append(b, cursorVersion)
	b = binary.BigEndian.AppendUint64(b, uint64(c.RecordedAt.UnixMicro()))
	b = binary.BigEndian.AppendUint64(b, uint64(c.Revision))
	b = append(b, c.EpisodeID...)
	b = binary.BigEndian.AppendUint32(b, crc32.ChecksumIEEE(b))
	return cursorEncoding.EncodeToString(b)
}

// decodeCursor accepts exactly the tokens encode produces.
func decodeCursor(token string) (historyCursor, error) {
	if len(token) > maxCursorToken {
		return historyCursor{}, errCursor
	}
	b, err := cursorEncoding.DecodeString(token)
	// The decoder skips line breaks; only the canonical spelling is a token.
	if err != nil || cursorEncoding.EncodeToString(b) != token || len(b) <= cursorFixed || len(b) > cursorFixed+maxCursorEpisode || b[0] != cursorVersion {
		return historyCursor{}, errCursor
	}
	body, sum := b[:len(b)-4], binary.BigEndian.Uint32(b[len(b)-4:])
	if crc32.ChecksumIEEE(body) != sum {
		return historyCursor{}, errCursor
	}
	micros := int64(binary.BigEndian.Uint64(body[1:9]))
	revision := int64(binary.BigEndian.Uint64(body[9:17]))
	episode := string(body[17:])
	// PostgreSQL text holds no NUL, so such an ID matches no row either.
	if micros <= 0 || revision < 1 || revision > maxRevision || !utf8.ValidString(episode) || strings.ContainsRune(episode, 0) {
		return historyCursor{}, errCursor
	}
	return historyCursor{RecordedAt: time.UnixMicro(micros).UTC(), EpisodeID: episode, Revision: revision}, nil
}
