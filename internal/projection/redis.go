package projection

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"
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
	fencePref  = "{sig}:rev:"
)

// applyScript commits one mutation. It returns {outcome, stream_gap}.
// Outcomes: "noepoch", "dup", "fenced", "inactive", "applied".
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
	kind := "upsert"
	if m.Withdraw {
		kind = "withdraw"
	}
	keys := []string{keyEpoch, keyGseq, keySeq, keyActive, keyView, keyExpiry, keyCursors, keyLog, fencePref + m.EpisodeID}
	args := []any{
		strconv.FormatUint(m.StreamSeq, 10), m.EpisodeID, m.Revision, kind, m.View,
		m.ExpiresAtMS, string(m.Signal), string(m.Change), s.cfg.FenceTTL.Milliseconds(), s.cfg.LogLength,
	}
	raw, err := applyScript.Run(ctx, s.rdb, keys, args...).Slice()
	if err != nil {
		return Result{}, fmt.Errorf("projection: apply: %w", err)
	}
	if len(raw) != 2 {
		return Result{}, fmt.Errorf("projection: apply returned %v", raw)
	}
	res := Result{StreamGap: raw[1] == int64(1)}
	switch raw[0] {
	case "noepoch":
		return Result{}, ErrNoEpoch
	case "dup":
		res.Outcome = Duplicate
	case "fenced":
		res.Outcome = Fenced
	case "inactive":
		res.Outcome = Inactive
	case "applied":
		res.Outcome = Applied
	default:
		return Result{}, fmt.Errorf("projection: apply returned outcome %v", raw[0])
	}
	return res, nil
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
