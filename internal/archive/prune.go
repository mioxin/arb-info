package archive

import (
	"context"
	"strings"
	"time"
)

// pruneSlack covers the lateness and tick delay by which a segment can
// outlast its nominal duration.
const pruneSlack = time.Minute

// Prune deletes whole segments of all markets that ended more than
// Retention before nowMS. It decides by the open time in the key, so it
// needs no manifest reads and also removes objects whose manifest was never
// written. A segment closes at most segmentDuration+pruneSlack after it
// opens, so nothing younger than Retention is deleted. The manifest goes
// first: an interrupted prune leaves an orphan object, never a manifest
// pointing at nothing.
func Prune(ctx context.Context, store Store, segmentDuration time.Duration, nowMS int64) (int, error) {
	keys, err := store.List(ctx, keyRoot)
	if err != nil {
		return 0, err
	}
	cutoff := nowMS - Retention.Milliseconds() - segmentDuration.Milliseconds() - pruneSlack.Milliseconds()
	var manifests, segments []string
	for _, k := range keys {
		openMS, ok := keyOpenMS(k)
		if !ok || openMS >= cutoff {
			continue
		}
		switch {
		case strings.HasSuffix(k, manifestSuffix):
			manifests = append(manifests, k)
		case strings.HasSuffix(k, segmentSuffix):
			segments = append(segments, k)
		}
	}
	if err := store.Delete(ctx, manifests); err != nil {
		return 0, err
	}
	if err := store.Delete(ctx, segments); err != nil {
		return 0, err
	}
	return len(segments), nil
}

// RunPruner prunes every interval until ctx ends, logging failures through
// report; a failed round is retried at the next interval.
func RunPruner(ctx context.Context, store Store, segmentDuration, interval time.Duration, report func(deleted int, err error)) {
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		n, err := Prune(ctx, store, segmentDuration, time.Now().UnixMilli())
		report(n, err)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}
