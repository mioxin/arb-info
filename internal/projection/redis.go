package projection

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/mioxin/arb-info/internal/signals"
)

// Redis keys share the {sig} hash tag so every script touches one slot.
const (
	keyEpoch   = "{sig}:epoch"
	keyGseq    = "{sig}:gseq"
	keySeq     = "{sig}:seq"
	keyActive  = "{sig}:active"
	keyView    = "{sig}:view"
	keyExpiry  = "{sig}:expiry"
	keyCursors = "{sig}:cursors"
	keyLog     = "{sig}:log"
	// keyPepoch maps each partition to its stored ownership epoch, the
	// canonical decimal of the last raising marker. A Redis restart empties
	// it: every mutation is then dropped until the owner re-asserts its
	// marker on the refresh the new projection epoch triggers (by design,
	// docs/decisions/partitions.md).
	keyPepoch = "{sig}:pepoch"
	fencePref = "{sig}:rev:"
)

// applyScript commits one mutation. It returns {outcome, stream_gap}.
// Outcomes: "noepoch", "dup", "epoch_fenced", "fenced", "inactive",
// "applied". The epoch fence mirrors signals.FenceEpoch for a mutation:
// applied only when the partition has a stored epoch equal to the
// mutation's. Both are canonical decimals written by Go, so string
// equality is numeric equality.
var applyScript = redis.NewScript(`
local epoch = redis.call('GET', KEYS[1])
if not epoch then return {'noepoch', 0} end
local seq = tonumber(ARGV[1])
local gap = 0
if seq > 0 then
  local last = tonumber(redis.call('GET', KEYS[3]) or '0')
  if seq == last then return {'dup', 0} end
  -- A jump lost messages; a lower sequence means the stream was recreated.
  -- Either way the writer requests an engine refresh.
  if last > 0 and (seq > last + 1 or seq < last) then gap = 1 end
  redis.call('SET', KEYS[3], seq)
end
if redis.call('HGET', KEYS[10], ARGV[11]) ~= ARGV[12] then return {'epoch_fenced', gap} end
local fence = KEYS[9]
local rev = tonumber(ARGV[3])
local cur = redis.call('GET', fence)
if cur and tonumber(cur) >= rev then return {'fenced', gap} end
redis.call('SET', fence, rev, 'PX', ARGV[9])
local episode = ARGV[2]
local view = ARGV[5]
if ARGV[4] == 'withdraw' then
  view = redis.call('HGET', KEYS[5], episode)
  if not view then return {'inactive', gap} end
  redis.call('HDEL', KEYS[4], episode)
  redis.call('HDEL', KEYS[5], episode)
  redis.call('ZREM', KEYS[6], episode)
else
  redis.call('HSET', KEYS[4], episode, ARGV[7])
  redis.call('HSET', KEYS[5], episode, view)
  redis.call('ZADD', KEYS[6], ARGV[6], episode)
end
local cursor = redis.call('HINCRBY', KEYS[7], view, 1)
local gseq = redis.call('INCR', KEYS[2])
redis.call('XADD', KEYS[8], 'MAXLEN', '~', ARGV[10], gseq .. '-0',
  'e', epoch, 'v', view, 'c', cursor, 'id', episode, 'x', ARGV[6], 'k', ARGV[4], 'm', ARGV[8])
return {'applied', gap}
`)

// raiseScript validates and applies one epoch marker whose close candidates
// Go has read and whose withdrawals Go has built. It returns {outcome,
// stream_gap}. Outcomes: "noepoch", "dup", "epoch_fenced" (a marker below
// the stored epoch), "retry" (a candidate changed since Go read it; nothing
// was written) and "raised".
//
// KEYS: the fixed keys 1-9 (epoch, gseq, seq, active, view, expiry,
// cursors, log, pepoch), then the revision fence of each candidate.
// ARGV: seq, partition, epoch, fence TTL, log length, then five values per
// candidate: episode, revision read, revision to set, expiry, withdrawal.
// Lua compares and places these Go-formatted strings; it never encodes a
// number with cjson.
//
// Script budget: O(candidates), at most pairs x 2 directions x views open
// episodes of one partition (36 in the demo topology), each a handful of
// O(1)/O(log n) commands: far below Redis's lua-time-limit.
var raiseScript = redis.NewScript(`
local epoch = redis.call('GET', KEYS[1])
if not epoch then return {'noepoch', 0} end
local seq = tonumber(ARGV[1])
local last = tonumber(redis.call('GET', KEYS[3]) or '0')
if seq == last then return {'dup', 0} end
local gap = 0
if last > 0 and (seq > last + 1 or seq < last) then gap = 1 end
local stored = redis.call('HGET', KEYS[9], ARGV[2])
if stored and tonumber(ARGV[3]) < tonumber(stored) then
  redis.call('SET', KEYS[3], seq)
  return {'epoch_fenced', gap}
end
local n = (#ARGV - 5) / 5
for i = 1, n do
  local a = 5 + (i - 1) * 5
  local id = ARGV[a + 1]
  if redis.call('HEXISTS', KEYS[4], id) == 0
    or redis.call('GET', KEYS[9 + i]) ~= ARGV[a + 2]
    or tonumber(redis.call('ZSCORE', KEYS[6], id)) ~= tonumber(ARGV[a + 4]) then
    return {'retry', gap}
  end
end
redis.call('SET', KEYS[3], seq)
redis.call('HSET', KEYS[9], ARGV[2], ARGV[3])
for i = 1, n do
  local a = 5 + (i - 1) * 5
  local id = ARGV[a + 1]
  local view = redis.call('HGET', KEYS[5], id)
  redis.call('HDEL', KEYS[4], id)
  redis.call('HDEL', KEYS[5], id)
  redis.call('ZREM', KEYS[6], id)
  redis.call('SET', KEYS[9 + i], ARGV[a + 3], 'PX', ARGV[4])
  local cursor = redis.call('HINCRBY', KEYS[7], view, 1)
  local gseq = redis.call('INCR', KEYS[2])
  redis.call('XADD', KEYS[8], 'MAXLEN', '~', ARGV[5], gseq .. '-0',
    'e', epoch, 'v', view, 'c', cursor, 'id', id, 'x', ARGV[a + 4], 'k', 'withdraw', 'm', ARGV[a + 5])
end
return {'raised', gap}
`)

// snapshotScript reads the whole state atomically.
var snapshotScript = redis.NewScript(`
local epoch = redis.call('GET', KEYS[1])
if not epoch then return false end
return {epoch, redis.call('GET', KEYS[2]) or '0', redis.call('HGETALL', KEYS[3]),
  redis.call('HGETALL', KEYS[4]), redis.call('HGETALL', KEYS[5]), redis.call('ZRANGE', KEYS[6], 0, -1, 'WITHSCORES')}
`)

// pruneScript removes up to ARGV[2] active signals that expired before
// ARGV[1], without a log entry.
var pruneScript = redis.NewScript(`
local ids = redis.call('ZRANGEBYSCORE', KEYS[3], '-inf', '(' .. ARGV[1], 'LIMIT', 0, ARGV[2])
for _, id in ipairs(ids) do
  redis.call('HDEL', KEYS[1], id)
  redis.call('HDEL', KEYS[2], id)
  redis.call('ZREM', KEYS[3], id)
end
return #ids
`)

// RedisConfig bounds the Redis store.
type RedisConfig struct {
	// FenceTTL keeps an episode's highest revision; it must exceed the
	// stream's MaxAge so no redelivery outlives its fence.
	FenceTTL time.Duration
	// LogLength is the approximate number of retained log entries.
	LogLength int64
}

// Redis is the shared projection store.
type Redis struct {
	rdb *redis.Client
	cfg RedisConfig
}

// NewRedis binds a store to a client.
func NewRedis(rdb *redis.Client, cfg RedisConfig) (*Redis, error) {
	if rdb == nil || cfg.FenceTTL <= 0 || cfg.LogLength <= 0 {
		return nil, errors.New("projection: redis client, fence TTL and log length are required")
	}
	return &Redis{rdb: rdb, cfg: cfg}, nil
}

// CheckVolatile verifies that Redis persists nothing and never evicts. A
// restart must empty the projection, so it can never come back with an old
// epoch and rewound cursors; an eviction would silently drop state.
// ErrNotVolatile reports a Redis configured to persist or evict data. It is
// a deployment error, never retried.
var ErrNotVolatile = errors.New("projection: redis must run without persistence and with noeviction")

func (s *Redis) CheckVolatile(ctx context.Context) error {
	want := map[string]string{"save": "", "appendonly": "no", "maxmemory-policy": "noeviction"}
	for key, value := range want {
		got, err := s.rdb.ConfigGet(ctx, key).Result()
		if err != nil {
			return fmt.Errorf("projection: read redis %s: %w", key, err)
		}
		if got[key] != value {
			return fmt.Errorf("%w: %s is %q, want %q", ErrNotVolatile, key, got[key], value)
		}
	}
	return nil
}

// EnsureEpoch creates the epoch if the store has none and reports whether
// it did. A created epoch means the projection starts empty.
func (s *Redis) EnsureEpoch(ctx context.Context) (epoch string, created bool, err error) {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", false, err
	}
	fresh := "proj-" + hex.EncodeToString(b[:])
	created, err = s.rdb.SetNX(ctx, keyEpoch, fresh, 0).Result()
	if err != nil {
		return "", false, fmt.Errorf("projection: create epoch: %w", err)
	}
	if created {
		return fresh, true, nil
	}
	epoch, err = s.rdb.Get(ctx, keyEpoch).Result()
	if err != nil {
		return "", false, fmt.Errorf("projection: read epoch: %w", err)
	}
	return epoch, false, nil
}

// Apply commits one mutation atomically.
func (s *Redis) Apply(ctx context.Context, m Mutation) (Result, error) {
	if m.Partition == "" {
		return Result{}, errors.New("projection: redis mutation without a partition")
	}
	kind := "upsert"
	if m.Withdraw {
		kind = "withdraw"
	}
	keys := []string{keyEpoch, keyGseq, keySeq, keyActive, keyView, keyExpiry, keyCursors, keyLog, fencePref + m.EpisodeID, keyPepoch}
	args := []any{
		strconv.FormatUint(m.StreamSeq, 10), m.EpisodeID, m.Revision, kind, m.View,
		m.ExpiresAtMS, string(m.Signal), string(m.Change), s.cfg.FenceTTL.Milliseconds(), s.cfg.LogLength,
		m.Partition, signals.FormatEpoch(m.Epoch),
	}
	res, err := runScript(ctx, s.rdb, applyScript, keys, args)
	if err != nil {
		return Result{}, fmt.Errorf("projection: apply: %w", err)
	}
	return res, nil
}

// raiseAttempts bounds one Raise: the first read and up to three re-reads
// after the maintenance prune changed a candidate in between.
const raiseAttempts = 4

// errRaiseRetry reports that a raise candidate changed between the read and
// the validate-and-apply script, which then wrote nothing.
var errRaiseRetry = errors.New("projection: raise candidates changed")

// Raise applies an epoch marker in two phases. Go reads the active
// episodes the raise would close with their revisions and expiries and
// builds their withdrawals (signals.CloseWithdrawal, as history does); one
// script then re-validates every candidate and applies the marker
// atomically, or writes nothing. Only the maintenance prune can change the
// candidates in between: the consumer host is the single writer, so no new
// candidate can appear. A changed candidate is re-read up to three times,
// then Raise fails and the consumer retries the message.
func (s *Redis) Raise(ctx context.Context, mk EpochMarker) (Result, error) {
	if mk.StreamSeq == 0 || mk.Partition == "" || mk.Epoch <= 0 {
		return Result{}, fmt.Errorf("projection: invalid epoch marker %+v", mk)
	}
	for attempt := range raiseAttempts {
		cands, err := s.raiseCandidates(ctx, mk)
		if err != nil {
			return Result{}, err
		}
		res, err := s.applyRaise(ctx, mk, cands)
		if !errors.Is(err, errRaiseRetry) {
			res.Retries = attempt
			return res, err
		}
	}
	return Result{}, fmt.Errorf("projection: raise of partition %s: candidates still changing after %d attempts", mk.Partition, raiseAttempts)
}

// raiseCandidate is an active episode a raise closes, as Go read it.
type raiseCandidate struct {
	id          string
	revision    string // the revision fence as read, re-validated by the script
	nextRev     int64
	expiresAtMS int64
}

// raiseCandidates reads the active episodes of the marker's partition
// opened under an older epoch that had not expired at the marker's time,
// in episode order.
func (s *Redis) raiseCandidates(ctx context.Context, mk EpochMarker) ([]raiseCandidate, error) {
	ids, err := s.rdb.HKeys(ctx, keyActive).Result()
	if err != nil {
		return nil, fmt.Errorf("projection: raise read: %w", err)
	}
	ids = slices.DeleteFunc(ids, func(id string) bool { return !mk.closes(id) })
	if len(ids) == 0 {
		return nil, nil
	}
	slices.Sort(ids)
	expiries := make([]*redis.FloatCmd, len(ids))
	revisions := make([]*redis.StringCmd, len(ids))
	if _, err := s.rdb.Pipelined(ctx, func(p redis.Pipeliner) error {
		for i, id := range ids {
			expiries[i] = p.ZScore(ctx, keyExpiry, id)
			revisions[i] = p.Get(ctx, fencePref+id)
		}
		return nil
	}); err != nil && !errors.Is(err, redis.Nil) {
		return nil, fmt.Errorf("projection: raise read: %w", err)
	}
	var out []raiseCandidate
	for i, id := range ids {
		x, err := expiries[i].Result()
		if errors.Is(err, redis.Nil) {
			continue // pruned since HKEYS
		}
		if err != nil {
			return nil, fmt.Errorf("projection: raise read expiry of %s: %w", id, err)
		}
		if int64(x) < mk.AtMS {
			continue
		}
		rev, err := revisions[i].Result()
		if err != nil {
			return nil, fmt.Errorf("projection: raise read revision of active %s: %w", id, err)
		}
		n, err := strconv.ParseInt(rev, 10, 64)
		if err != nil {
			return nil, fmt.Errorf("projection: raise revision of %s: %w", id, err)
		}
		out = append(out, raiseCandidate{id: id, revision: rev, nextRev: n + 1, expiresAtMS: int64(x)})
	}
	return out, nil
}

// applyRaise runs the validate-and-apply script for candidates read by
// raiseCandidates.
func (s *Redis) applyRaise(ctx context.Context, mk EpochMarker, cands []raiseCandidate) (Result, error) {
	keys := make([]string, 0, 9+len(cands))
	keys = append(keys, keyEpoch, keyGseq, keySeq, keyActive, keyView, keyExpiry, keyCursors, keyLog, keyPepoch)
	args := make([]any, 0, 5+5*len(cands))
	args = append(args, strconv.FormatUint(mk.StreamSeq, 10), mk.Partition, signals.FormatEpoch(mk.Epoch),
		s.cfg.FenceTTL.Milliseconds(), s.cfg.LogLength)
	for _, c := range cands {
		keys = append(keys, fencePref+c.id)
		args = append(args, c.id, c.revision, strconv.FormatInt(c.nextRev, 10), strconv.FormatInt(c.expiresAtMS, 10),
			string(mk.closeChange(c.id, c.nextRev, c.expiresAtMS)))
	}
	res, err := runScript(ctx, s.rdb, raiseScript, keys, args)
	if errors.Is(err, errRaiseRetry) {
		return Result{}, err
	}
	if err != nil {
		return Result{}, fmt.Errorf("projection: raise: %w", err)
	}
	if res.Outcome == Raised {
		res.Closed = len(cands)
	}
	return res, nil
}

// scriptOutcomes maps the outcomes the apply and raise scripts return.
var scriptOutcomes = map[string]Outcome{
	"dup": Duplicate, "epoch_fenced": EpochFenced, "fenced": Fenced,
	"inactive": Inactive, "applied": Applied, "raised": Raised,
}

// runScript runs a script that returns {outcome, stream_gap}.
func runScript(ctx context.Context, rdb *redis.Client, script *redis.Script, keys []string, args []any) (Result, error) {
	raw, err := script.Run(ctx, rdb, keys, args...).Slice()
	if err != nil {
		return Result{}, err
	}
	if len(raw) != 2 {
		return Result{}, fmt.Errorf("script returned %v", raw)
	}
	switch raw[0] {
	case "noepoch":
		return Result{}, ErrNoEpoch
	case "retry":
		return Result{}, errRaiseRetry
	}
	outcome, ok := scriptOutcomes[str(raw[0])]
	if !ok {
		return Result{}, fmt.Errorf("script returned outcome %v", raw[0])
	}
	return Result{Outcome: outcome, StreamGap: raw[1] == int64(1)}, nil
}

// Prune removes up to limit signals that expired before nowMS.
func (s *Redis) Prune(ctx context.Context, nowMS int64, limit int) (int, error) {
	n, err := pruneScript.Run(ctx, s.rdb, []string{keyActive, keyView, keyExpiry}, nowMS, limit).Int()
	if err != nil {
		return 0, fmt.Errorf("projection: prune: %w", err)
	}
	return n, nil
}

// Snapshot reads the whole state atomically.
func (s *Redis) Snapshot(ctx context.Context) (State, error) {
	raw, err := snapshotScript.Run(ctx, s.rdb, []string{keyEpoch, keyGseq, keyCursors, keyActive, keyView, keyExpiry}).Slice()
	if errors.Is(err, redis.Nil) {
		return State{}, ErrNoEpoch
	}
	if err != nil {
		return State{}, fmt.Errorf("projection: snapshot: %w", err)
	}
	if len(raw) != 6 {
		return State{}, fmt.Errorf("projection: snapshot returned %d parts", len(raw))
	}
	st := State{Epoch: str(raw[0]), Cursors: map[string]int64{}, Active: map[string]Item{}}
	if st.Gseq, err = strconv.ParseInt(str(raw[1]), 10, 64); err != nil {
		return State{}, fmt.Errorf("projection: snapshot gseq: %w", err)
	}
	cursors, active, views, expiry := pairs(raw[2]), pairs(raw[3]), pairs(raw[4]), pairs(raw[5])
	for view, c := range cursors {
		if st.Cursors[view], err = strconv.ParseInt(c, 10, 64); err != nil {
			return State{}, fmt.Errorf("projection: snapshot cursor: %w", err)
		}
	}
	for id, sig := range active {
		x, err := strconv.ParseFloat(expiry[id], 64)
		if err != nil {
			return State{}, fmt.Errorf("projection: snapshot expiry of %s: %w", id, err)
		}
		st.Active[id] = Item{View: views[id], ExpiresAtMS: int64(x), Signal: json.RawMessage(sig)}
	}
	return st, nil
}

// Head returns the epoch and global sequence in one round trip.
func (s *Redis) Head(ctx context.Context) (string, int64, error) {
	vals, err := s.rdb.MGet(ctx, keyEpoch, keyGseq).Result()
	if err != nil {
		return "", 0, fmt.Errorf("projection: head: %w", err)
	}
	epoch := str(vals[0])
	if epoch == "" {
		return "", 0, ErrNoEpoch
	}
	gseq := int64(0)
	if g := str(vals[1]); g != "" {
		if gseq, err = strconv.ParseInt(g, 10, 64); err != nil {
			return "", 0, fmt.Errorf("projection: head gseq: %w", err)
		}
	}
	return epoch, gseq, nil
}

// Tail returns log entries after gseq, blocking up to block for the first.
func (s *Redis) Tail(ctx context.Context, afterGseq int64, block time.Duration) ([]Entry, error) {
	streams, err := s.rdb.XRead(ctx, &redis.XReadArgs{
		Streams: []string{keyLog, strconv.FormatInt(afterGseq, 10) + "-0"},
		Block:   block,
		Count:   512,
	}).Result()
	if errors.Is(err, redis.Nil) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("projection: tail: %w", err)
	}
	var out []Entry
	for _, st := range streams {
		for _, msg := range st.Messages {
			e, err := decodeEntry(msg)
			if err != nil {
				return nil, err
			}
			out = append(out, e)
		}
	}
	return out, nil
}

func decodeEntry(msg redis.XMessage) (Entry, error) {
	id, _, _ := strings.Cut(msg.ID, "-")
	gseq, err := strconv.ParseInt(id, 10, 64)
	if err != nil {
		return Entry{}, fmt.Errorf("projection: log id %q: %w", msg.ID, err)
	}
	field := func(k string) string { v, _ := msg.Values[k].(string); return v }
	cursor, err := strconv.ParseInt(field("c"), 10, 64)
	if err != nil {
		return Entry{}, fmt.Errorf("projection: log cursor: %w", err)
	}
	e := Entry{Gseq: gseq, Epoch: field("e"), View: field("v"), Cursor: cursor, Episode: field("id"), Change: json.RawMessage(field("m"))}
	if field("k") == "upsert" {
		expires, err := strconv.ParseInt(field("x"), 10, 64)
		if err != nil {
			return Entry{}, fmt.Errorf("projection: log expiry: %w", err)
		}
		var raw struct {
			Signal json.RawMessage `json:"signal"`
		}
		if err := json.Unmarshal(e.Change, &raw); err != nil {
			return Entry{}, fmt.Errorf("projection: log change: %w", err)
		}
		e.Item = &Item{View: e.View, ExpiresAtMS: expires, Signal: raw.Signal}
	}
	return e, nil
}

func str(v any) string {
	s, _ := v.(string)
	return s
}

func pairs(v any) map[string]string {
	list, _ := v.([]any)
	out := make(map[string]string, len(list)/2)
	for i := 0; i+1 < len(list); i += 2 {
		out[str(list[i])] = str(list[i+1])
	}
	return out
}
