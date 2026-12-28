package archive

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"
)

// WriterConfig configures one market's archive writer.
type WriterConfig struct {
	Store  Store
	Market Market
	RunID  string
	// SegmentDuration is the minimum coverage of a segment on the record
	// clock; Lateness is how long a silent segment stays open past it for
	// records still in flight.
	SegmentDuration time.Duration
	Lateness        time.Duration
	QueueLen        int
	// UploadBudget is the time to store one segment, retries included.
	UploadBudget time.Duration
	Logger       *slog.Logger
	// NowMS is the wall clock, injectable for tests.
	NowMS func() int64
}

// NewRunID draws the random per-process run identifier.
func NewRunID() string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

// Writer archives one market. The market loop goroutine owns the open
// segment (Start, Append, Tick, Finish); one uploader goroutine (Run)
// compresses and writes closed segments. Nothing on the market loop's path
// performs I/O or waits for the uploader.
type Writer struct {
	cfg   WriterConfig
	open  *openSegment
	next  int64
	queue chan *openSegment

	mu     sync.Mutex
	status Status
	// pending holds incomplete intervals not yet carried by a manifest.
	pending          []Interval
	pendingTruncated bool
	lastWritten      int64
}

type openSegment struct {
	index   int64
	openMS  int64
	closeMS int64
	saved   Saved
	raw     []byte
	records int
	lastAt  int64
	ranges  []SeqRange
}

// Status is the archive's externally visible health for one market.
type Status struct {
	Market           Market     `json:"market"`
	RunID            string     `json:"run_id"`
	Written          int64      `json:"written"`
	Failed           int64      `json:"failed"`
	Dropped          int64      `json:"dropped"`
	LateRecords      int64      `json:"late_records"`
	IncompleteMS     int64      `json:"incomplete_ms"`
	LastWrittenIndex int64      `json:"last_written_index"`
	LastSuccessMS    int64      `json:"last_success_ms"`
	LastError        string     `json:"last_error,omitempty"`
	RecentIncomplete []Interval `json:"recent_incomplete"`
}

const recentIncomplete = 16

func NewWriter(cfg WriterConfig) *Writer {
	if cfg.SegmentDuration <= 0 {
		cfg.SegmentDuration = time.Minute
	}
	if cfg.Lateness <= 0 {
		cfg.Lateness = time.Second
	}
	if cfg.QueueLen <= 0 {
		cfg.QueueLen = 4
	}
	if cfg.UploadBudget <= 0 {
		// 45 s of a minute: a restart of the store takes about 20 s. Always
		// less than a segment, or the queue would fill during an outage.
		cfg.UploadBudget = cfg.SegmentDuration * 3 / 4
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	if cfg.NowMS == nil {
		cfg.NowMS = func() int64 { return time.Now().UnixMilli() }
	}
	if cfg.RunID == "" {
		cfg.RunID = NewRunID()
	}
	return &Writer{
		cfg:         cfg,
		queue:       make(chan *openSegment, cfg.QueueLen),
		lastWritten: -1,
		status: Status{
			Market: cfg.Market, RunID: cfg.RunID, LastWrittenIndex: -1,
			RecentIncomplete: []Interval{},
		},
	}
}

// Start opens the run's first segment from the reducer's current state.
func (w *Writer) Start(saved Saved) {
	w.openAt(w.cfg.NowMS(), saved)
}

func (w *Writer) openAt(openMS int64, saved Saved) {
	w.open = &openSegment{index: w.next, openMS: openMS, saved: saved}
	w.next++
}

// Due reports whether a record stamped atMS belongs to a new segment; the
// caller then rotates with the book state before that record. A segment is
// never closed inside a millisecond that already has records, so every
// record lies inside its segment's coverage.
func (w *Writer) Due(atMS int64, size int) bool {
	o := w.open
	if o.records > 0 && atMS <= o.lastAt {
		return false
	}
	return atMS >= o.openMS+w.cfg.SegmentDuration.Milliseconds() || len(o.raw)+size+1 > rotateBytes
}

// Rotate closes the open segment at closeMS and opens the next one there.
func (w *Writer) Rotate(closeMS int64, saved Saved) {
	closeMS = max(closeMS, w.open.lastAt+1, w.open.openMS+1)
	w.close(closeMS)
	w.openAt(closeMS, saved)
}

// LastAt is the newest record time of the open segment, or its open time.
func (w *Writer) LastAt() int64 { return max(w.open.lastAt, w.open.openMS) }

// Append adds one raw record line. epoch is the generation the record
// belongs to, kind and seq its native sequence span for the manifest.
func (w *Writer) Append(line []byte, atMS int64, epoch string, firstSeq, lastSeq uint64, hasSeq bool) {
	o := w.open
	if atMS < o.openMS {
		// The feed stamped this record before the segment opened: a
		// silent segment was closed before it arrived. Replay of that
		// interval cannot include it, so the interval is incomplete.
		w.mu.Lock()
		w.status.LateRecords++
		w.mu.Unlock()
		w.markIncomplete(Interval{FromMS: atMS, ToMS: o.openMS}, "late record")
	}
	o.raw = append(append(o.raw, line...), '\n')
	o.records++
	o.lastAt = max(o.lastAt, atMS)
	if !hasSeq {
		return
	}
	if n := len(o.ranges); n > 0 && o.ranges[n-1].Epoch == epoch {
		o.ranges[n-1].FirstSeq = min(o.ranges[n-1].FirstSeq, firstSeq)
		o.ranges[n-1].LastSeq = max(o.ranges[n-1].LastSeq, lastSeq)
		return
	}
	o.ranges = append(o.ranges, SeqRange{Epoch: epoch, FirstSeq: firstSeq, LastSeq: lastSeq})
}

// Tick closes a silent segment once its coverage and lateness have
// passed on the wall clock, keeping coverage contiguous in quiet markets.
func (w *Writer) Tick(saved func() Saved) {
	now := w.cfg.NowMS()
	limit := w.open.openMS + w.cfg.SegmentDuration.Milliseconds() + w.cfg.Lateness.Milliseconds()
	if now >= limit {
		w.Rotate(now-w.cfg.Lateness.Milliseconds(), saved())
	}
}

// Finish closes the open segment at shutdown; Run then drains the queue.
func (w *Writer) Finish() {
	if w.open == nil {
		return
	}
	w.close(max(w.cfg.NowMS(), w.open.lastAt+1, w.open.openMS+1))
	w.open = nil
	close(w.queue)
}

func (w *Writer) close(closeMS int64) {
	o := w.open
	o.closeMS = closeMS
	select {
	case w.queue <- o:
	default:
		w.mu.Lock()
		w.status.Dropped++
		w.mu.Unlock()
		w.markIncomplete(Interval{FromMS: o.openMS, ToMS: o.closeMS}, "upload queue full")
	}
}

func (w *Writer) markIncomplete(iv Interval, cause string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	var truncated bool
	w.pending, truncated = mergeIncomplete(w.pending, iv)
	w.pendingTruncated = w.pendingTruncated || truncated
	w.status.IncompleteMS += iv.ToMS - iv.FromMS
	w.status.RecentIncomplete, _ = mergeIncomplete(w.status.RecentIncomplete, iv)
	if n := len(w.status.RecentIncomplete); n > recentIncomplete {
		w.status.RecentIncomplete = w.status.RecentIncomplete[n-recentIncomplete:]
	}
	w.cfg.Logger.Warn("archive interval incomplete", "market", w.cfg.Market.String(),
		"from_ms", iv.FromMS, "to_ms", iv.ToMS, "cause", cause)
}

// Status returns a copy of the market's archive status.
func (w *Writer) Status() Status {
	w.mu.Lock()
	defer w.mu.Unlock()
	s := w.status
	s.RecentIncomplete = append([]Interval{}, w.status.RecentIncomplete...)
	return s
}

// Run uploads closed segments in order until Finish closes the queue. Once
// ctx ends, uploads continue for at most drain; then the in-flight upload is
// cancelled and every segment still queued is recorded as incomplete, so
// shutdown stays inside the container's grace period even with S3 down.
func (w *Writer) Run(ctx context.Context, drain time.Duration) {
	uploadCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	defer cancel()
	stop := context.AfterFunc(ctx, func() { time.AfterFunc(drain, cancel) })
	defer stop()
	for seg := range w.queue {
		if uploadCtx.Err() != nil {
			w.fail(seg, errors.New("shutdown drain budget exhausted"))
			continue
		}
		w.upload(uploadCtx, seg)
	}
}

func (w *Writer) upload(ctx context.Context, seg *openSegment) {
	blob, sum, err := encodeSegment(seg.saved, seg.raw)
	if err != nil {
		w.fail(seg, err)
		return
	}
	w.mu.Lock()
	incomplete := append([]Interval{}, w.pending...)
	truncated := w.pendingTruncated
	gap := seg.index == 0 || seg.index != w.lastWritten+1
	w.mu.Unlock()
	mf := Manifest{
		Format: seg.saved.Format, Exchange: w.cfg.Market.Exchange, Instrument: w.cfg.Market.Instrument,
		RunID: w.cfg.RunID, Index: seg.index, OpenMS: seg.openMS, CloseMS: seg.closeMS,
		Records: seg.records, Ranges: append([]SeqRange{}, seg.ranges...),
		Checkpoint: seg.saved.Info,
		SHA256:     sum, Bytes: int64(len(blob)), Gap: gap || len(incomplete) > 0,
		Incomplete: incomplete, IncompleteTruncated: truncated,
	}
	if mf.Ranges == nil {
		mf.Ranges = []SeqRange{}
	}
	manifest, err := json.Marshal(mf)
	if err != nil {
		w.fail(seg, err)
		return
	}
	key := segmentKey(w.cfg.Market, seg.openMS, w.cfg.RunID, seg.index)
	budget, cancel := context.WithTimeout(ctx, w.cfg.UploadBudget)
	defer cancel()
	// The first failed attempt is logged: the budget is long, and an outage
	// that ends within it leaves no other trace.
	logged := false
	put := func(key string, body []byte) error {
		return retry(budget, func() error {
			err := w.cfg.Store.Put(budget, key, body)
			if err != nil && !logged {
				logged = true
				w.cfg.Logger.Warn("archive upload failed; trying again", "market", w.cfg.Market.String(),
					"index", seg.index, "budget", w.cfg.UploadBudget, "error", err)
			}
			return err
		})
	}
	if err = put(key, blob); err == nil {
		err = put(ManifestKey(key), manifest)
	}
	if err != nil {
		w.fail(seg, err)
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	w.lastWritten = seg.index
	w.pending = subtractIntervals(w.pending, incomplete)
	if len(w.pending) == 0 {
		w.pendingTruncated = false
	}
	w.status.Written++
	w.status.LastWrittenIndex = seg.index
	w.status.LastSuccessMS = w.cfg.NowMS()
	w.status.LastError = ""
}

func (w *Writer) fail(seg *openSegment, err error) {
	w.mu.Lock()
	w.status.Failed++
	w.status.LastError = err.Error()
	w.mu.Unlock()
	w.markIncomplete(Interval{FromMS: seg.openMS, ToMS: seg.closeMS}, fmt.Sprintf("upload failed: %v", err))
}

// retry runs op with exponential backoff until it succeeds or ctx ends.
func retry(ctx context.Context, op func() error) error {
	wait := 200 * time.Millisecond
	for {
		err := op()
		if err == nil {
			return nil
		}
		select {
		case <-ctx.Done():
			return err
		case <-time.After(wait):
		}
		wait = min(2*wait, 2*time.Second)
	}
}
