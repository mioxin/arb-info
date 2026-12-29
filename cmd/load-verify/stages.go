package main

import (
	"context"
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/nats-io/nats.go/jetstream"
	"github.com/prometheus/common/expfmt"
	"github.com/prometheus/common/model"

	"github.com/mioxin/arb-info/internal/lifecycle"
	"github.com/mioxin/arb-info/internal/loadprofile"
	"github.com/mioxin/arb-info/internal/notify"
	"github.com/mioxin/arb-info/internal/signals"
)

const (
	sampleEvery = time.Second
	// drainWithin bounds the wait for the consumers after the only step of a
	// run. After a step of a ramp the next one needs them without a backlog,
	// and a step that failed can leave one that lasts longer than the step.
	drainWithin       = time.Minute
	drainBetweenSteps = 45 * time.Minute
	// engineLogWithin is longer than the period of the engines' counters.
	engineLogWithin = 45 * time.Second
)

// consumerNames are the durable consumers of the signal stream, one per
// stage after the engines.
var consumerNames = []string{lifecycle.HistoryConsumer, lifecycle.ProjectionConsumer, notify.ConsumerName}

// consumerState is the position of one consumer.
type consumerState struct {
	pending uint64
	floor   uint64        // stream sequence up to which all is handled
	age     time.Duration // of the oldest message that waits
}

func (s *stand) consumer(ctx context.Context, name string) (consumerState, error) {
	c, err := s.js.Consumer(ctx, signals.StreamName, name)
	if err != nil {
		return consumerState{}, fmt.Errorf("consumer %s: %w", name, err)
	}
	info := c.CachedInfo()
	st := consumerState{pending: info.NumPending + uint64(info.NumAckPending), floor: info.AckFloor.Stream}
	if st.pending == 0 {
		return st, nil
	}
	stream, err := s.js.Stream(ctx, signals.StreamName)
	if err != nil {
		return consumerState{}, err
	}
	switch m, err := stream.GetMsg(ctx, st.floor+1); {
	case err == nil:
		st.age = time.Since(m.Time)
	case errors.Is(err, jetstream.ErrMsgNotFound): // the stream has let go of it
		st.age = time.Since(stream.CachedInfo().State.FirstTime)
	default:
		return consumerState{}, err
	}
	return st, nil
}

// agePoint is the age of a consumer's oldest waiting message at a moment.
type agePoint struct {
	at  time.Time
	age time.Duration
}

// longestAbove is the longest time without a break that the age exceeded
// limit. Points within one of the excused intervals end a break-free time.
func longestAbove(points []agePoint, limit time.Duration, excused []interval) (longest time.Duration) {
	var since time.Time
	for _, p := range points {
		if p.age <= limit || within(p.at, excused) {
			since = time.Time{}
			continue
		}
		if since.IsZero() {
			since = p.at
		}
		// The first point stands for the period it was read in.
		longest = max(longest, p.at.Sub(since)+sampleEvery)
	}
	return longest
}

type interval struct{ from, to time.Time }

func within(at time.Time, list []interval) bool {
	for _, i := range list {
		if !at.Before(i.from) && at.Before(i.to) {
			return true
		}
	}
	return false
}

// recovering lists the bursts of a window, each with the time the profile
// gives the system to recover from it.
func recovering(p loadprofile.Profile, from, to time.Time) []interval {
	var out []interval
	for _, start := range p.BurstsBetween(from.Add(-p.Burst.Duration-p.Rules.BurstRecovery), to) {
		out = append(out, interval{start, start.Add(p.Burst.Duration + p.Rules.BurstRecovery)})
	}
	return out
}

// consumption is the CPU and memory of a process or container over a window.
type consumption struct {
	read func() (cpu time.Duration, memory int64, err error)

	first, last     time.Duration
	firstAt, lastAt time.Time
	now, peak       float64 // cores in the last second, and the most
	memory          int64
}

func (u *consumption) sample(at time.Time) error {
	cpu, memory, err := u.read()
	if err != nil {
		return err
	}
	if u.firstAt.IsZero() {
		u.first, u.firstAt = cpu, at
	} else {
		u.now = (cpu - u.last).Seconds() / at.Sub(u.lastAt).Seconds()
		u.peak = max(u.peak, u.now)
	}
	u.last, u.lastAt, u.memory = cpu, at, max(u.memory, memory)
	return nil
}

func (u *consumption) cores() float64 {
	if !u.lastAt.After(u.firstAt) {
		return 0
	}
	return (u.last - u.first).Seconds() / u.lastAt.Sub(u.firstAt).Seconds()
}

// sampler reads every second what tells the stages apart: the backlog of
// each consumer, and the CPU and memory of each process and container.
type sampler struct {
	stand      *stand
	ages       map[string][]agePoint
	first      map[string]consumerState
	last       map[string]consumerState
	pending    map[string]uint64 // the most messages that waited
	usage      map[string]*consumption
	idle       *consumption // of the CPUs of the system, for whatever runs there
	containers map[string]containerState

	lastAt   time.Time
	hole     time.Duration // the longest time without a sample
	restarts int
	timeline *csv.Writer // every sample, a column for each value
	columns  []string    // the names in usage, in order
}

func newSampler(ctx context.Context, s *stand, systemThreads int, timeline io.Writer) (*sampler, error) {
	m := &sampler{
		timeline: csv.NewWriter(timeline),
		idle:     &consumption{read: func() (time.Duration, int64, error) { return idleTime(systemThreads) }},
		stand:    s, ages: map[string][]agePoint{}, first: map[string]consumerState{}, last: map[string]consumerState{},
		pending: map[string]uint64{}, usage: map[string]*consumption{}, containers: map[string]containerState{},
	}
	for _, p := range s.processes() {
		// The feeds are named after their step; the venue is enough here.
		name := p.Name
		if i := strings.Index(name, "market-data"); i > 0 {
			name = name[i:]
		}
		m.usage[name] = &consumption{read: func() (time.Duration, int64, error) { return processUsage(p.PID()) }}
	}
	list, err := s.containers(ctx)
	if err != nil {
		return nil, err
	}
	for _, c := range list {
		dir, err := cgroupOf(c.pid)
		if err != nil {
			return nil, err
		}
		m.containers[c.service] = c
		m.usage[c.service] = &consumption{read: func() (time.Duration, int64, error) { return cgroupUsage(dir) }}
	}
	m.columns = slices.Sorted(maps.Keys(m.usage))
	header := []string{"at"}
	for _, name := range consumerNames {
		header = append(header, name+"_waiting", name+"_age_ms")
	}
	for _, name := range m.columns {
		header = append(header, name+"_cores")
	}
	return m, m.timeline.Write(append(header, "idle_cores"))
}

// record adds a line to the timeline.
func (m *sampler) record(at time.Time) error {
	line := []string{at.UTC().Format("15:04:05.0")}
	for _, name := range consumerNames {
		st := m.last[name]
		line = append(line, strconv.FormatUint(st.pending, 10), strconv.FormatInt(st.age.Milliseconds(), 10))
	}
	for _, name := range m.columns {
		line = append(line, number(m.usage[name].now))
	}
	return m.timeline.Write(append(line, number(m.idle.now)))
}

// run samples until ctx ends or a guard stops the run.
func (m *sampler) run(ctx context.Context) error {
	m.lastAt = time.Now()
	t := time.NewTicker(sampleEvery)
	defer t.Stop()
	for n := 0; ; n++ {
		if err := m.sample(ctx); err != nil && ctx.Err() == nil {
			return err
		}
		if n%10 == 0 {
			if err := m.stand.checkDisk(); err != nil {
				return err
			}
		}
		select {
		case <-ctx.Done():
			m.hole = max(m.hole, time.Since(m.lastAt))
			m.timeline.Flush()
			return errors.Join(m.timeline.Error(), m.countRestarts(context.WithoutCancel(ctx)))
		case <-t.C:
		}
	}
}

// sample takes one reading. A stage that does not answer leaves a hole; a
// service that ended stops the run.
func (m *sampler) sample(ctx context.Context) error {
	if err := m.stand.alive(); err != nil {
		m.restarts++
		return err
	}
	at := time.Now()
	reading, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	states := map[string]consumerState{}
	for _, name := range consumerNames {
		st, err := m.stand.consumer(reading, name)
		if err != nil {
			return nil
		}
		states[name] = st
	}
	if m.idle.sample(at) != nil {
		return nil
	}
	for _, u := range m.usage {
		if u.sample(at) != nil {
			return nil
		}
	}
	for name, st := range states {
		if _, ok := m.first[name]; !ok {
			m.first[name] = st
		}
		m.last[name] = st
		m.pending[name] = max(m.pending[name], st.pending)
		m.ages[name] = append(m.ages[name], agePoint{at, st.age})
	}
	now := time.Now()
	m.hole = max(m.hole, now.Sub(m.lastAt))
	m.lastAt = now
	return m.record(at)
}

func (m *sampler) countRestarts(ctx context.Context) error {
	list, err := m.stand.containers(ctx)
	if err != nil {
		return err
	}
	running := map[string]containerState{}
	for _, c := range list {
		running[c.service] = c
	}
	for name, before := range m.containers {
		if now := running[name]; !now.healthy || now.startedAt != before.startedAt {
			m.restarts++
		}
	}
	return nil
}

const tick = 10 * time.Millisecond // USER_HZ is 100 on every Linux Go runs on

// idleTime adds up the idle time of the first CPUs of the machine.
func idleTime(cpus int) (idle time.Duration, _ int64, err error) {
	for i := range cpus {
		// user, nice, system, idle, iowait
		f := strings.Fields(procLine("/proc/stat", fmt.Sprintf("cpu%d ", i)))
		if len(f) < 5 {
			return 0, 0, fmt.Errorf("/proc/stat has no CPU %d", i)
		}
		for _, v := range f[3:5] {
			n, parseErr := strconv.ParseInt(v, 10, 64)
			idle, err = idle+time.Duration(n)*tick, errors.Join(err, parseErr)
		}
	}
	return idle, 0, err
}

// procLine returns what follows a prefix at the start of a line.
func procLine(file, prefix string) string {
	raw, err := os.ReadFile(file)
	if err != nil {
		return ""
	}
	for line := range strings.Lines(string(raw)) {
		if rest, ok := strings.CutPrefix(line, prefix); ok {
			return rest
		}
	}
	return ""
}

// processUsage reads the CPU time and resident memory of a process.
func processUsage(pid int) (time.Duration, int64, error) {
	raw, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return 0, 0, err
	}
	// The name in parentheses may hold spaces. After it come the fields
	// from the third on: utime is 14, stime 15, rss 24.
	f := strings.Fields(string(raw[strings.LastIndexByte(string(raw), ')')+1:]))
	if len(f) < 22 {
		return 0, 0, errors.New("unexpected format of /proc/PID/stat")
	}
	user, err1 := strconv.ParseInt(f[11], 10, 64)
	system, err2 := strconv.ParseInt(f[12], 10, 64)
	pages, err3 := strconv.ParseInt(f[21], 10, 64)
	return time.Duration(user+system) * tick, pages * int64(os.Getpagesize()), errors.Join(err1, err2, err3)
}

// cgroupOf finds the cgroup (version 2) of a container's main process.
func cgroupOf(pid int) (string, error) {
	raw, err := os.ReadFile(fmt.Sprintf("/proc/%d/cgroup", pid))
	if err != nil {
		return "", err
	}
	path, ok := strings.CutPrefix(strings.TrimSpace(string(raw)), "0::")
	if !ok || strings.Contains(path, "\n") {
		return "", errors.New("the containers are not in cgroups of version 2, so their CPU cannot be read")
	}
	return "/sys/fs/cgroup" + path, nil
}

// cgroupUsage reads the CPU time and the memory without the page cache.
func cgroupUsage(dir string) (time.Duration, int64, error) {
	micros, err1 := statValue(dir+"/cpu.stat", "usage_usec")
	memory, err2 := statValue(dir+"/memory.stat", "anon")
	return time.Duration(micros) * time.Microsecond, memory, errors.Join(err1, err2)
}

// statValue reads a "name value" line.
func statValue(file, name string) (int64, error) {
	return strconv.ParseInt(strings.TrimSpace(procLine(file, name+" ")), 10, 64)
}

// counters are the totals the services keep themselves. A step is the
// difference of two readings.
type counters struct {
	Published     int64 // book states of the feeds
	Rejected      int64 // records a feed could not use
	Merged        int64 // of those, replaced by a newer one before an engine calculated with them
	Late          int64 // of those, older than max_age_ms when an engine got them
	PublisherLost int64 // lifecycle events an engine could not publish
	PublishGaps   int64 // of those, the ones history recorded as a gap
	StreamGaps    int64 // events the stream let go of before history read them
	// Refused is what the API's limits refused, by reason; nil when it does
	// not say.
	Refused map[string]float64
	// Sizes in bytes.
	Database, WAL, Archive int64
	Stream                 *jetstream.StreamInfo
}

// streamWindow is how long the stream keeps a message at the rate between
// two readings: its age limit, or less when it reaches its size first.
func streamWindow(before, after *jetstream.StreamInfo, elapsed time.Duration) time.Duration {
	limit, st := after.Config, after.State
	arrived := st.LastSeq - before.State.LastSeq
	if arrived == 0 || st.Msgs == 0 || limit.MaxBytes <= 0 {
		return limit.MaxAge
	}
	held := float64(limit.MaxBytes) / (float64(st.Bytes) / float64(st.Msgs)) // messages
	return min(limit.MaxAge, time.Duration(held/float64(arrived)*float64(elapsed)))
}

// readFeeds adds the counters of the running feeds.
func (s *stand) readFeeds(ctx context.Context, c *counters) error {
	for _, p := range s.feeds {
		var status struct {
			Markets []struct {
				Published int64 `json:"published_states"`
				Rejected  int64 `json:"rejected_records"`
			} `json:"markets"`
		}
		if err := getJSON(ctx, p.Base+"/v1/archive/status", &status); err != nil {
			return fmt.Errorf("%s: %w", p.Name, err)
		}
		for _, m := range status.Markets {
			c.Published += m.Published
			c.Rejected += m.Rejected
		}
	}
	return nil
}

// readRefused reads the API's counter of refused requests.
func (s *stand) readRefused(ctx context.Context, c *counters) error {
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+s.apiAddr+"/metrics", nil)
	if err != nil {
		return err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("metrics of the API: status %d", resp.StatusCode)
	}
	parser := expfmt.NewTextParser(model.LegacyValidation)
	families, err := parser.TextToMetricFamilies(resp.Body)
	if err != nil {
		return err
	}
	c.Refused = nil
	for _, m := range families["arb_api_refused_total"].GetMetric() {
		if c.Refused == nil {
			c.Refused = map[string]float64{}
		}
		for _, l := range m.GetLabel() {
			c.Refused[l.GetValue()] = m.GetCounter().GetValue() // reason is its only label
		}
	}
	return nil
}

// refusedSince is what was refused between two readings, by reason and in
// total. Both are nil when a reading is missing or a counter went down: then
// nobody knows.
func refusedSince(before, after map[string]float64) (byReason map[string]float64, total *float64) {
	if len(before) == 0 || len(after) == 0 {
		return nil, nil
	}
	for reason, n := range before {
		if now, shown := after[reason]; !shown || now < n {
			return nil, nil
		}
	}
	byReason, total = map[string]float64{}, new(float64)
	for reason, n := range after {
		byReason[reason] = n - before[reason]
		*total += byReason[reason]
	}
	return byReason, total
}

// readStorage adds the sizes and the gaps in the database.
func (s *stand) readStorage(ctx context.Context, c *counters) error {
	err := s.pool.QueryRow(ctx, `SELECT
		(SELECT coalesce(sum(lost_count), 0)::bigint FROM arb.signal_history_gaps WHERE kind = 'publish'),
		(SELECT coalesce(sum(lost_count), 0)::bigint FROM arb.signal_history_gaps WHERE kind = 'stream'),
		pg_database_size(current_database()), pg_wal_lsn_diff(pg_current_wal_lsn(), '0/0')::bigint`).
		Scan(&c.PublishGaps, &c.StreamGaps, &c.Database, &c.WAL)
	if err != nil {
		return err
	}
	stream, err := s.js.Stream(ctx, signals.StreamName)
	if err != nil {
		return err
	}
	c.Stream = stream.CachedInfo()
	out, err := s.composeOutput(ctx, "exec", "-T", "s3", "du", "-sk", "/data")
	if err != nil {
		return err
	}
	size, _, _ := strings.Cut(out, "\t")
	kb, err := strconv.ParseInt(size, 10, 64)
	c.Archive = kb << 10
	return err
}

// engineLine is the line each engine logs every 30 s.
var engineLine = regexp.MustCompile(`engine runtime"? publisher="enqueued=\d+ acked=\d+ duplicate=\d+ dropped=(\d+) failed=(\d+)" merged_books=(\d+) late_books=(\d+)`)

// readEngines adds the counters each engine logged last and returns how many
// times each has logged them. An engine that has not yet logged any adds
// nothing.
func (s *stand) readEngines(c *counters) (logged []int, err error) {
	for i := range s.profile.Engines {
		raw, err := os.ReadFile(s.logPath(loadprofile.EngineName(i)))
		if err != nil {
			return nil, err
		}
		lines := engineLine.FindAllSubmatch(raw, -1)
		logged = append(logged, len(lines))
		if len(lines) == 0 {
			continue
		}
		var n [4]int64
		for j, value := range lines[len(lines)-1][1:] {
			if n[j], err = strconv.ParseInt(string(value), 10, 64); err != nil {
				return nil, err
			}
		}
		c.PublisherLost += n[0] + n[1]
		c.Merged += n[2]
		c.Late += n[3]
	}
	return logged, nil
}

// waitEngines returns after every engine has logged its counters again.
func (s *stand) waitEngines(ctx context.Context) error {
	before, err := s.readEngines(new(counters))
	if err != nil {
		return err
	}
	for deadline := time.Now().Add(engineLogWithin); ; pause(ctx, time.Second) {
		now, err := s.readEngines(new(counters))
		if err != nil {
			return err
		}
		waiting := false
		for i := range now {
			waiting = waiting || now[i] == before[i]
		}
		if !waiting {
			return nil
		}
		if ctx.Err() != nil || time.Now().After(deadline) {
			return errors.New("an engine did not log its counters")
		}
	}
}

func getJSON(ctx context.Context, url string, out any) error {
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("status %d", resp.StatusCode)
	}
	return json.NewDecoder(resp.Body).Decode(out)
}
