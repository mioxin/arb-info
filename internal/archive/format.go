// Package archive writes ordered L2 feed records as verifiable compressed
// segments in object storage and replays a market's book at a point in
// time from them. Every segment starts with the reducer's complete saved
// state, so each one is self-contained: a lost or damaged segment affects
// only its own interval, and exact replay resumes at the next intact one.
package archive

import (
	"bufio"
	"bytes"
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/klauspost/compress/zstd"
)

// FormatBinanceDepth is the Binance-style diff-depth format reduced by
// internal/book (see BinanceDepth); other venues register their own.
const FormatBinanceDepth = "binance-depth-v1"

const (
	keyRoot        = "l2/"
	segmentSuffix  = ".ndjson.zst"
	manifestSuffix = ".json"
	// maxSegmentBytes caps both the raw buffer of an open segment and the
	// decoded size accepted on replay.
	maxSegmentBytes = 16 << 20
	// MaxLineBytes caps one record; the market loop rejects longer lines.
	MaxLineBytes = 1 << 20
	// rotateBytes leaves room for records that share the last millisecond,
	// which must stay in the same segment.
	rotateBytes   = maxSegmentBytes - 4*MaxLineBytes
	maxIncomplete = 32
)

// Market names one archived feed. Both parts become key components after
// sanitizing, so a hostile or odd instrument name cannot escape its prefix.
type Market struct {
	Exchange   string `json:"exchange"`
	Instrument string `json:"instrument"`
}

var unsafeToken = regexp.MustCompile(`[^A-Za-z0-9._-]`)

func token(s string) string {
	t := unsafeToken.ReplaceAllString(strings.ReplaceAll(s, "/", "-"), "_")
	if t == "" || strings.Trim(t, ".") == "" {
		return "_"
	}
	return t
}

// Prefix is the object-key prefix holding the market's segments.
func (m Market) Prefix() string {
	return keyRoot + token(m.Exchange) + "/" + token(m.Instrument) + "/"
}

func (m Market) String() string { return m.Exchange + ":" + m.Instrument }

// Interval is a half-open millisecond range [From, To).
type Interval struct {
	FromMS int64 `json:"from_ms"`
	ToMS   int64 `json:"to_ms"`
}

// SeqRange is the native sequence range one epoch covered in a segment.
type SeqRange struct {
	Epoch    string `json:"epoch"`
	FirstSeq uint64 `json:"first_seq"`
	LastSeq  uint64 `json:"last_seq"`
}

// CheckpointInfo summarizes the segment's starting book for listings.
type CheckpointInfo struct {
	Epoch       string `json:"epoch"`
	BookVersion int64  `json:"book_version"`
	Quality     string `json:"quality"`
}

// Manifest describes one written segment. A segment object without its
// manifest does not exist for replay.
type Manifest struct {
	Format              string         `json:"format"`
	Exchange            string         `json:"exchange"`
	Instrument          string         `json:"instrument"`
	RunID               string         `json:"run_id"`
	Index               int64          `json:"index"`
	OpenMS              int64          `json:"open_ms"`
	CloseMS             int64          `json:"close_ms"`
	Records             int            `json:"records"`
	Ranges              []SeqRange     `json:"ranges"`
	Checkpoint          CheckpointInfo `json:"checkpoint"`
	SHA256              string         `json:"sha256"`
	Bytes               int64          `json:"bytes"`
	Gap                 bool           `json:"gap"`
	Incomplete          []Interval     `json:"incomplete"`
	IncompleteTruncated bool           `json:"incomplete_truncated,omitempty"`
}

// header is the first line of every segment.
// The checkpoint is the reducer's saved state in the segment's format.
type header struct {
	Format     string `json:"format"`
	Checkpoint any    `json:"checkpoint"`
}

// rawHeader is header as read back, before the format is resolved.
type rawHeader struct {
	Format     string          `json:"format"`
	Checkpoint json.RawMessage `json:"checkpoint"`
}

// segmentKey orders keys of one market by open time, then run and index.
func segmentKey(m Market, openMS int64, runID string, index int64) string {
	return fmt.Sprintf("%s%013d-%s-%06d%s", m.Prefix(), openMS, runID, index, segmentSuffix)
}

// ManifestKey is the manifest object key of a segment key.
func ManifestKey(segment string) string {
	return strings.TrimSuffix(segment, segmentSuffix) + manifestSuffix
}

// SegmentKey is the segment object key a manifest describes.
func (mf Manifest) SegmentKey() string {
	return segmentKey(Market{mf.Exchange, mf.Instrument}, mf.OpenMS, mf.RunID, mf.Index)
}

// keyOpenMS parses the open time out of a segment or manifest key.
func keyOpenMS(key string) (int64, bool) {
	name := key[strings.LastIndexByte(key, '/')+1:]
	head, _, ok := strings.Cut(name, "-")
	if !ok || len(head) != 13 {
		return 0, false
	}
	ms, err := strconv.ParseInt(head, 10, 64)
	return ms, err == nil
}

var (
	encoderOnce sync.Once
	encoder     *zstd.Encoder
	decoderOnce sync.Once
	decoder     *zstd.Decoder
)

func zstdEncoder() *zstd.Encoder {
	encoderOnce.Do(func() {
		encoder, _ = zstd.NewWriter(nil, zstd.WithEncoderConcurrency(1))
	})
	return encoder
}

func zstdDecoder() *zstd.Decoder {
	decoderOnce.Do(func() {
		decoder, _ = zstd.NewReader(nil, zstd.WithDecoderConcurrency(1), zstd.WithDecoderMaxMemory(2*maxSegmentBytes))
	})
	return decoder
}

// errOversize marks a segment the reader would reject: written anyway it
// would count as archived yet never replay, so the writer fails it instead.
var errOversize = errors.New("archive: segment exceeds the replay size limits")

// encodeSegment compresses the header line and the raw record lines. It
// refuses a segment outside the limits decodeSegment and S3Store.Get accept.
func encodeSegment(saved Saved, raw []byte) ([]byte, string, error) {
	head, err := json.Marshal(header{Format: saved.Format, Checkpoint: saved.Value})
	if err != nil {
		return nil, "", err
	}
	if len(head)+1 > maxSegmentBytes || len(head)+1+len(raw) > 2*maxSegmentBytes {
		return nil, "", fmt.Errorf("%w: header %d bytes, records %d bytes", errOversize, len(head), len(raw))
	}
	plain := make([]byte, 0, len(head)+1+len(raw))
	plain = append(append(append(plain, head...), '\n'), raw...)
	blob := zstdEncoder().EncodeAll(plain, nil)
	if len(blob) > 2*maxSegmentBytes {
		return nil, "", fmt.Errorf("%w: compressed %d bytes", errOversize, len(blob))
	}
	sum := sha256.Sum256(blob)
	return blob, hex.EncodeToString(sum[:]), nil
}

// errCorrupt marks a segment whose bytes do not match its manifest or do
// not decode; errFormat a segment of a format this build cannot reduce.
var (
	errCorrupt = errors.New("archive: corrupt segment")
	errFormat  = errors.New("archive: unsupported format")
)

// decodeSegment verifies the object against its manifest before touching
// its content, then returns the header and the raw record lines. The header
// format must match the manifest; resolving it is the caller's.
func decodeSegment(mf Manifest, blob []byte) (rawHeader, [][]byte, error) {
	sum := sha256.Sum256(blob)
	if int64(len(blob)) != mf.Bytes || hex.EncodeToString(sum[:]) != mf.SHA256 {
		return rawHeader{}, nil, fmt.Errorf("%w: size or SHA-256 mismatch", errCorrupt)
	}
	plain, err := zstdDecoder().DecodeAll(blob, nil)
	if err != nil {
		return rawHeader{}, nil, fmt.Errorf("%w: %v", errCorrupt, err)
	}
	scanner := bufio.NewScanner(bytes.NewReader(plain))
	scanner.Buffer(make([]byte, 0, 64<<10), maxSegmentBytes)
	if !scanner.Scan() {
		return rawHeader{}, nil, fmt.Errorf("%w: missing header", errCorrupt)
	}
	var h rawHeader
	if err := json.Unmarshal(scanner.Bytes(), &h); err != nil {
		return rawHeader{}, nil, fmt.Errorf("%w: header: %v", errCorrupt, err)
	}
	if h.Format != mf.Format {
		return rawHeader{}, nil, fmt.Errorf("%w: header format %q, manifest says %q", errCorrupt, h.Format, mf.Format)
	}
	var lines [][]byte
	for scanner.Scan() {
		lines = append(lines, bytes.Clone(scanner.Bytes()))
	}
	if err := scanner.Err(); err != nil {
		return rawHeader{}, nil, fmt.Errorf("%w: %v", errCorrupt, err)
	}
	if len(lines) != mf.Records {
		return rawHeader{}, nil, fmt.Errorf("%w: %d records, manifest says %d", errCorrupt, len(lines), mf.Records)
	}
	return h, lines, nil
}

// mergeIncomplete inserts an interval in time order and merges it with
// every interval it overlaps or touches; losses can be reported out of
// order (a queue-full drop before an older segment's upload failure). It
// reports whether the list had to drop its oldest entries.
func mergeIncomplete(list []Interval, iv Interval) ([]Interval, bool) {
	all := make([]Interval, 0, len(list)+1)
	all = append(all, list...)
	all = append(all, iv)
	slices.SortFunc(all, func(a, b Interval) int { return cmp.Compare(a.FromMS, b.FromMS) })
	merged := all[:1]
	for _, cur := range all[1:] {
		last := &merged[len(merged)-1]
		if cur.FromMS <= last.ToMS {
			last.ToMS = max(last.ToMS, cur.ToMS)
			continue
		}
		merged = append(merged, cur)
	}
	if len(merged) > maxIncomplete {
		return merged[len(merged)-maxIncomplete:], true
	}
	return merged, false
}

// subtractIntervals removes the parts of list covered by any interval in
// remove: what a written manifest carried leaves only newer losses pending.
func subtractIntervals(list, remove []Interval) []Interval {
	var out []Interval
	for _, iv := range list {
		parts := []Interval{iv}
		for _, r := range remove {
			var next []Interval
			for _, p := range parts {
				if r.ToMS <= p.FromMS || r.FromMS >= p.ToMS {
					next = append(next, p)
					continue
				}
				if p.FromMS < r.FromMS {
					next = append(next, Interval{p.FromMS, r.FromMS})
				}
				if r.ToMS < p.ToMS {
					next = append(next, Interval{r.ToMS, p.ToMS})
				}
			}
			parts = next
		}
		out = append(out, parts...)
	}
	return out
}
