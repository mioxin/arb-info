package main

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/mioxin/arb-info/internal/archive"
	"github.com/mioxin/arb-info/internal/book"
	"github.com/mioxin/arb-info/internal/marketdata"
	"github.com/mioxin/arb-info/internal/marketdata/formats"
	"github.com/mioxin/arb-info/internal/marketdata/synthetic"
	"github.com/mioxin/arb-info/internal/marketmetrics"
)

type checker struct {
	h                *harness
	ctx              context.Context
	controlDir       string
	runStart, runEnd int64
	outages          []archive.Interval
	markets          []archive.Market
}

const segMS = segmentSeconds * 1000

func (c *checker) all() error {
	feeds, err := marketdata.LoadFeeds(c.h.env.feeds)
	if err != nil {
		return err
	}
	for _, m := range feeds.Markets {
		c.markets = append(c.markets, archive.Market{Exchange: m.Exchange, Instrument: m.Instrument})
	}
	for _, m := range c.markets {
		if err := c.controlChecks(m); err != nil {
			return err
		}
		if err := c.structureChecks(m); err != nil {
			return err
		}
	}
	if err := c.metricChecks(); err != nil {
		return err
	}
	// Destructive scenarios run last: they damage and prune the archive.
	if err := c.damageChecks(c.markets[0]); err != nil {
		return err
	}
	return c.retentionCheck(c.markets[len(c.markets)-1])
}

// nearOutage is the window where non-exact replay is the expected outcome:
// segments open across the outage may have failed after their retries.
// Before it, one and a half segments cover the segment that was open when
// the outage began, its lateness and its upload.
func (c *checker) nearOutage(at int64) bool {
	for _, o := range c.outages {
		if at >= o.FromMS-3*segMS/2 && at < o.ToMS+3*segMS {
			return true
		}
	}
	return false
}

// registry is the format registry the replay checks resolve segments against.
var registry = formats.Registry()

func (c *checker) replay(m archive.Market, at int64) (archive.Result, error) {
	return archive.Replay(c.ctx, c.h.store, registry, m, at, time.Now().UnixMilli())
}

func loadControl(path string) ([]synthetic.Control, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var out []synthetic.Control
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64<<10), 4<<20)
	for sc.Scan() {
		var ctl synthetic.Control
		if err := json.Unmarshal(sc.Bytes(), &ctl); err != nil {
			return nil, err
		}
		out = append(out, ctl)
	}
	return out, sc.Err()
}

// controlChecks are scenarios 1, 2 and 5: replay against the feed's own
// true book and expected readiness.
func (c *checker) controlChecks(m archive.Market) error {
	control, err := loadControl(marketdata.ControlFile(c.controlDir, m.Exchange, m.Instrument))
	if err != nil {
		return err
	}
	var books, matched, deletions, invalid, invalidOK, unexpected int
	var firstMismatch string
	for i, ctl := range control {
		// A later record stamped in the same millisecond would be part of
		// replay at that time; the feed stamps strictly increasing times,
		// but keep the rule explicit.
		if i+1 < len(control) && control[i+1].AtMS == ctl.AtMS {
			continue
		}
		wantBook := ctl.Bids != nil
		if !wantBook && ctl.Expect != "invalid" {
			continue
		}
		if !wantBook && i%3 != 0 { // a third of the invalid points suffice
			continue
		}
		res, err := c.replay(m, ctl.AtMS)
		if err != nil {
			return err
		}
		if !res.Exact {
			if !c.nearOutage(ctl.AtMS) {
				unexpected++
				if firstMismatch == "" {
					firstMismatch = fmt.Sprintf("at %d: not exact (%s: %s)", ctl.AtMS, res.Reason, res.Detail)
				}
			}
			continue
		}
		if wantBook {
			books++
			if res.Ready && sameLevels(res.State.Bids, ctl.Bids) && sameLevels(res.State.Asks, ctl.Asks) {
				matched++
				if ctl.Deleted {
					deletions++
				}
			} else if firstMismatch == "" {
				firstMismatch = fmt.Sprintf("at %d: book differs from control (ready=%v)", ctl.AtMS, res.Ready)
			}
			continue
		}
		invalid++
		if !res.Ready {
			invalidOK++
		} else if firstMismatch == "" {
			firstMismatch = fmt.Sprintf("at %d: control expects invalid, replay is ready", ctl.AtMS)
		}
	}
	c.h.record(fmt.Sprintf("1 intermediate books (%s)", m),
		">= 20 control books, every one reproduced exactly (all levels, decimal strings), exact and ready; non-exact replay only around the outage",
		fmt.Sprintf("%d control books, %d reproduced; %d unexpected non-exact; %s", books, matched, unexpected, orNone(firstMismatch)),
		books >= 20 && matched == books && unexpected == 0)
	c.h.record(fmt.Sprintf("2 level deletion (%s)", m),
		">= 1 control point right after a level deletion, reproduced with the level gone",
		fmt.Sprintf("%d deletion points reproduced", deletions), deletions >= 1)
	c.h.record(fmt.Sprintf("5 disruptions (%s)", m),
		">= 10 points where the control expects an invalid book (reconnect, injected gap); replay is exact and not ready at each",
		fmt.Sprintf("%d invalid points, %d not ready on replay", invalid, invalidOK),
		invalid >= 10 && invalidOK == invalid)
	return nil
}

func orNone(s string) string {
	if s == "" {
		return "no mismatch"
	}
	return "first mismatch " + s
}

func sameLevels(got []book.Level, want [][2]string) bool {
	if len(got) != len(want) {
		return false
	}
	for i := range got {
		if got[i].Price != want[i][0] || got[i].Quantity != want[i][1] {
			return false
		}
	}
	return true
}

// structureChecks are scenarios 3, 4 and 9b.
func (c *checker) structureChecks(m archive.Market) error {
	mfs, err := archive.ListManifests(c.ctx, c.h.store, m)
	if err != nil {
		return err
	}
	if len(mfs) < 10 {
		c.h.record(fmt.Sprintf("archive written (%s)", m), ">= 10 segments", fmt.Sprintf("%d segments", len(mfs)), false)
		return nil
	}
	first := mfs[0]
	saved, err := archive.Checkpoint(c.ctx, c.h.store, registry, first.SegmentKey())
	if err != nil {
		return err
	}
	start, err := shapeOf(saved)
	if err != nil {
		return fmt.Errorf("segment %s: %w", first.SegmentKey(), err)
	}
	res, err := c.replay(m, first.OpenMS)
	if err != nil {
		return err
	}
	// A Binance book waits for the bridging delta; a native venue book is
	// ready exactly when its opening snapshot was applied.
	readyOK := res.Ready == (start.readyOnSnapshot && res.Applied == 1)
	c.h.record(fmt.Sprintf("3 replay from empty state (%s)", m),
		"the run's first segment (index 0, gap) starts from the empty book; replay at its open (only the opening snapshot applied) is exact, and not ready where the format needs a bridging delta",
		fmt.Sprintf("format=%s index=%d gap=%v empty checkpoint=%v; replay exact=%v ready=%v applied=%d", saved.Format, first.Index, first.Gap, start.empty, res.Exact, res.Ready, res.Applied),
		first.Index == 0 && first.Gap && start.empty && res.Exact && readyOK && res.Applied <= 1)

	pairs, agreeing, syncing := 0, 0, 0
	var firstBad string
	for k := 0; k+1 < len(mfs); k++ {
		a, b := mfs[k], mfs[k+1]
		if b.RunID != a.RunID || b.Index != a.Index+1 {
			continue
		}
		end, err1 := archive.ReplaySegment(c.ctx, c.h.store, registry, a.SegmentKey())
		nextSaved, err2 := archive.Checkpoint(c.ctx, c.h.store, registry, b.SegmentKey())
		if err1 != nil || err2 != nil {
			return fmt.Errorf("segment pair %d: %v %v", a.Index, err1, err2)
		}
		pairs++
		if reflect.DeepEqual(end, nextSaved) {
			agreeing++
		} else if firstBad == "" {
			firstBad = fmt.Sprintf("index %d", a.Index)
		}
		if next, err := shapeOf(nextSaved); err != nil {
			return fmt.Errorf("segment %s: %w", b.SegmentKey(), err)
		} else if next.recovering {
			syncing++
		}
	}
	c.h.record(fmt.Sprintf("4 segment boundaries (%s)", m),
		"replaying all of segment k equals segment k+1's checkpoint for every adjacent pair; >= 1 checkpoint taken mid-recovery (Binance: syncing with buffered deltas; native venues: invalid, waiting for a snapshot)",
		fmt.Sprintf("%d pairs, %d agree (%s), %d checkpoints taken mid-recovery", pairs, agreeing, orNone(firstBad), syncing),
		pairs > 0 && agreeing == pairs && syncing >= 1)

	var carried *archive.Manifest
	for i := range mfs {
		if mfs[i].Gap && len(mfs[i].Incomplete) > 0 && mfs[i].OpenMS >= c.outages[0].FromMS {
			carried = &mfs[i]
			break
		}
	}
	if carried == nil {
		c.h.record(fmt.Sprintf("9b archive gap recorded (%s)", m), "a manifest after the outage carries gap and the incomplete interval", "none found", false)
		return nil
	}
	lost := carried.Incomplete[0]
	inside, err := c.replay(m, lost.FromMS+1)
	if err != nil {
		return err
	}
	after, err := c.replay(m, carried.OpenMS)
	if err != nil {
		return err
	}
	c.h.record(fmt.Sprintf("9b archive gap recorded (%s)", m),
		"after S3 returns, the next manifest has gap=true and the incomplete interval; replay inside it is not exact; replay at that manifest's start is exact",
		fmt.Sprintf("manifest index %d incomplete %v; inside exact=%v reason=%s; after exact=%v", carried.Index, carried.Incomplete, inside.Exact, inside.Reason, after.Exact),
		!inside.Exact && after.Exact && lost.FromMS < c.outages[0].ToMS && lost.ToMS > c.outages[0].FromMS)
	return nil
}

// damageChecks are scenarios 6 and 7 on segments away from the outage.
func (c *checker) damageChecks(m archive.Market) error {
	mfs, err := archive.ListManifests(c.ctx, c.h.store, m)
	if err != nil {
		return err
	}
	var candidates []archive.Manifest
	for i := 1; i+1 < len(mfs); i++ {
		v, next := mfs[i], mfs[i+1]
		if !c.nearOutage(v.OpenMS) && !c.nearOutage(next.OpenMS) && next.Index == v.Index+1 && mfs[i-1].Index == v.Index-1 {
			candidates = append(candidates, v)
		}
	}
	type damage struct {
		name, want string
		apply      func(seg string) error
	}
	s := c.h.store
	damages := []damage{
		{"6 missing segment: both objects deleted", archive.ReasonMissingSegment, func(seg string) error {
			return s.Delete(c.ctx, []string{archive.ManifestKey(seg), seg})
		}},
		{"6 missing segment: object deleted", archive.ReasonMissingSegment, func(seg string) error { return s.Delete(c.ctx, []string{seg}) }},
		{"6 missing segment: manifest deleted", archive.ReasonMissingSegment, func(seg string) error {
			return s.Delete(c.ctx, []string{archive.ManifestKey(seg)})
		}},
		{"7 corrupt segment: flipped byte", archive.ReasonCorruptSegment, func(seg string) error {
			b, err := s.Get(c.ctx, seg)
			if err != nil {
				return err
			}
			b[len(b)/2] ^= 0xff
			return s.Put(c.ctx, seg, b)
		}},
		{"7 corrupt segment: unparsable manifest", archive.ReasonCorruptSegment, func(seg string) error {
			return s.Put(c.ctx, archive.ManifestKey(seg), []byte(`{"format":`))
		}},
	}
	// Victims are at least two indexes apart so every damage has intact
	// neighbours.
	var victims []archive.Manifest
	for _, v := range candidates {
		if len(victims) == 0 || v.Index > victims[len(victims)-1].Index+1 {
			victims = append(victims, v)
		}
	}
	if len(victims) < len(damages) {
		c.h.record("6/7 damaged segments", fmt.Sprintf(">= %d separated intact segments", len(damages)), fmt.Sprintf("%d", len(victims)), false)
		return nil
	}
	byIndex := map[int64]archive.Manifest{}
	for _, mf := range mfs {
		byIndex[mf.Index] = mf
	}
	for i, d := range damages {
		victim := victims[i]
		next := byIndex[victim.Index+1]
		if err := d.apply(victim.SegmentKey()); err != nil {
			return err
		}
		inside, err := c.replay(m, victim.OpenMS+segMS/2)
		if err != nil {
			return err
		}
		resumed, err := c.replay(m, next.OpenMS)
		if err != nil {
			return err
		}
		c.h.record(fmt.Sprintf("%s (%s)", d.name, m),
			fmt.Sprintf("replay inside the segment is not exact with %s, resume_at_ms is the next segment's start %d, replay there is exact", d.want, next.OpenMS),
			fmt.Sprintf("inside exact=%v reason=%s resume=%d; at resume exact=%v", inside.Exact, inside.Reason, inside.ResumeAtMS, resumed.Exact),
			!inside.Exact && inside.Reason == d.want && inside.ResumeAtMS == next.OpenMS && resumed.Exact)
	}
	return nil
}

// retentionCheck is scenario 8: prune with an injected clock.
func (c *checker) retentionCheck(m archive.Market) error {
	mfs, err := archive.ListManifests(c.ctx, c.h.store, m)
	if err != nil {
		return err
	}
	if len(mfs) < 5 {
		return fmt.Errorf("too few segments for the retention check")
	}
	boundary := mfs[3]
	now := boundary.OpenMS + archive.Retention.Milliseconds() + segMS + time.Minute.Milliseconds()
	keys, err := c.h.store.List(c.ctx, "l2/")
	if err != nil {
		return err
	}
	expected := 0
	for _, k := range keys {
		if strings.HasSuffix(k, ".ndjson.zst") && openOf(k) < boundary.OpenMS {
			expected++
		}
	}
	// Independent of Prune's own arithmetic: every segment it may delete
	// must have closed more than 24 h before now.
	tooYoung := 0
	for _, mk := range c.markets {
		all, err := archive.ListManifests(c.ctx, c.h.store, mk)
		if err != nil {
			return err
		}
		for _, mf := range all {
			if mf.OpenMS < boundary.OpenMS && mf.CloseMS >= now-archive.Retention.Milliseconds() {
				tooYoung++
			}
		}
	}
	deleted, err := archive.Prune(c.ctx, c.h.store, segmentSeconds*time.Second, now)
	if err != nil {
		return err
	}
	left, err := c.h.store.List(c.ctx, "l2/")
	if err != nil {
		return err
	}
	survivorsYoung := !slices.ContainsFunc(left, func(k string) bool { return openOf(k) < boundary.OpenMS })
	before, err := archive.Replay(c.ctx, c.h.store, registry, m, mfs[1].OpenMS+segMS/2, now)
	if err != nil {
		return err
	}
	at, err := archive.Replay(c.ctx, c.h.store, registry, m, boundary.OpenMS, now)
	if err != nil {
		return err
	}
	c.h.record(fmt.Sprintf("8 retention boundary (%s)", m),
		fmt.Sprintf("prune at injected now deletes exactly the %d segments that ended more than 24 h before it, keeps the rest; replay before reports retention and resumes at %d; replay at the boundary is exact", expected, boundary.OpenMS),
		fmt.Sprintf("deleted %d (%d of them closed within 24 h), only younger keys left=%v; before exact=%v reason=%s resume=%d; at boundary exact=%v", deleted, tooYoung, survivorsYoung, before.Exact, before.Reason, before.ResumeAtMS, at.Exact),
		tooYoung == 0 && deleted == expected && expected > 0 && survivorsYoung && !before.Exact && before.Reason == archive.ReasonRetention && before.ResumeAtMS == boundary.OpenMS && at.Exact)
	return nil
}

func openOf(key string) int64 {
	name := key[strings.LastIndexByte(key, '/')+1:]
	ms, _ := strconv.ParseInt(strings.SplitN(name, "-", 2)[0], 10, 64)
	return ms
}

type exported struct {
	Metric     map[string]string `json:"metric"`
	Values     []float64         `json:"values"`
	Timestamps []int64           `json:"timestamps"`
}

func (c *checker) vmRequest(method, path string, q url.Values) ([]byte, error) {
	req, err := http.NewRequestWithContext(c.ctx, method, strings.TrimRight(c.h.env.metricsURL, "/")+path+"?"+q.Encode(), nil)
	if err != nil {
		return nil, err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%s: status %d: %s", path, resp.StatusCode, body)
	}
	return body, err
}

func (c *checker) export(match string) ([]exported, error) {
	body, err := c.vmRequest(http.MethodGet, "/api/v1/export", url.Values{
		"match[]": {match}, "start": {strconv.FormatInt(c.runStart/1000-5, 10)}, "end": {strconv.FormatInt(c.runEnd/1000+5, 10)},
	})
	if err != nil {
		return nil, err
	}
	var out []exported
	dec := json.NewDecoder(strings.NewReader(string(body)))
	for dec.More() {
		var e exported
		if err := dec.Decode(&e); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, nil
}

// metricChecks is scenario 10.
func (c *checker) metricChecks() error {
	if _, err := c.vmRequest(http.MethodPost, "/internal/force_flush", nil); err != nil {
		return err
	}
	time.Sleep(2 * time.Second)
	body, err := c.vmRequest(http.MethodGet, "/api/v1/series", url.Values{
		"match[]": {`{__name__=~"arb_l2_.*"}`},
		"start":   {strconv.FormatInt(c.runStart/1000-5, 10)}, "end": {strconv.FormatInt(c.runEnd/1000+5, 10)},
	})
	if err != nil {
		return err
	}
	var series struct {
		Data []map[string]string `json:"data"`
	}
	if err := json.Unmarshal(body, &series); err != nil {
		return err
	}
	badLabels := 0
	for _, s := range series.Data {
		for k := range s {
			if k != "__name__" && k != "exchange" && k != "instrument" {
				badLabels++
			}
		}
	}
	want := len(c.markets) * 6
	c.h.record("10 metric series and labels",
		fmt.Sprintf("arb_l2_* series count = markets x 6 = %d; labels only exchange and instrument", want),
		fmt.Sprintf("%d series, %d unexpected labels", len(series.Data), badLabels),
		len(series.Data) == want && badLabels == 0)

	for _, m := range c.markets {
		sel := fmt.Sprintf(`{exchange=%q,instrument=%q}`, m.Exchange, m.Instrument)
		ready, err := c.export(marketmetrics.SeriesReady + sel)
		if err != nil {
			return err
		}
		bids, err := c.export(marketmetrics.SeriesBestBid + sel)
		if err != nil {
			return err
		}
		if len(ready) != 1 || len(bids) != 1 {
			c.h.record(fmt.Sprintf("10 per-second samples (%s)", m), "one ready and one best-bid series", fmt.Sprintf("%d, %d", len(ready), len(bids)), false)
			continue
		}
		ts := ready[0].Timestamps
		contiguous, whole := true, true
		readySet := map[int64]bool{}
		for i, t := range ts {
			whole = whole && t%1000 == 0
			if i > 0 && t-ts[i-1] != 1000 {
				contiguous = false
			}
			if ready[0].Values[i] == 1 {
				readySet[t] = true
			}
		}
		span := (c.runEnd - c.runStart) / 1000
		pricesOnlyReady := len(bids[0].Timestamps) == len(readySet)
		for _, t := range bids[0].Timestamps {
			pricesOnlyReady = pricesOnlyReady && readySet[t]
		}
		c.h.record(fmt.Sprintf("10 per-second samples (%s)", m),
			fmt.Sprintf("arb_l2_ready: one point per whole second, contiguous, covering the ~%d s run; prices exactly in the ready seconds", span),
			fmt.Sprintf("%d ready points (whole=%v contiguous=%v), %d ready seconds, %d best-bid points (only ready=%v)", len(ts), whole, contiguous, len(readySet), len(bids[0].Timestamps), pricesOnlyReady),
			whole && contiguous && int64(len(ts)) >= span-5 && pricesOnlyReady && len(readySet) > 0)

		compared, equal := 0, 0
		step := max(1, len(bids[0].Timestamps)/30)
		for i := 0; i < len(bids[0].Timestamps); i += step {
			t := bids[0].Timestamps[i]
			res, err := c.replay(m, t)
			if err != nil {
				return err
			}
			if !res.Exact {
				continue
			}
			compared++
			if res.Ready && len(res.State.Bids) > 0 {
				if v, err := strconv.ParseFloat(res.State.Bids[0].Price, 64); err == nil && v == bids[0].Values[i] {
					equal++
				}
			}
		}
		c.h.record(fmt.Sprintf("10 best bid equals replay (%s)", m),
			">= 20 sampled seconds: arb_l2_best_bid at t equals the best bid of replay(at = t)",
			fmt.Sprintf("%d compared, %d equal", compared, equal), compared >= 20 && equal == compared)
	}
	return nil
}

// checkpointShape is what the structure checks need to know about a
// checkpoint, whatever its format.
type checkpointShape struct {
	empty           bool // no levels, nothing buffered, never snapshotted
	recovering      bool // taken while the book waits to recover
	readyOnSnapshot bool // the format needs no bridging delta
}

func shapeOf(saved archive.Saved) (checkpointShape, error) {
	if s, ok := saved.Value.(book.Saved); ok {
		return checkpointShape{
			empty:      s.BookVersion == 1 && !s.Snapshotted && len(s.Bids) == 0 && len(s.Asks) == 0 && len(s.Buffer) == 0,
			recovering: len(s.Buffer) > 0 && !s.Snapshotted,
		}, nil
	}
	// Native venue formats: inspect the restored book, not its fields.
	raw, err := json.Marshal(saved.Value)
	if err != nil {
		return checkpointShape{}, err
	}
	f, ok := registry[saved.Format]
	if !ok {
		return checkpointShape{}, fmt.Errorf("checkpoint format %q is not registered", saved.Format)
	}
	r, err := f.Restore(raw)
	if err != nil {
		return checkpointShape{}, err
	}
	st := r.State()
	return checkpointShape{
		empty:           r.Version() == 0 && len(st.Bids) == 0 && len(st.Asks) == 0,
		recovering:      r.Version() > 0 && saved.Info.Quality != "ready",
		readyOnSnapshot: true,
	}, nil
}
