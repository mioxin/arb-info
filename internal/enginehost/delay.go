package enginehost

import (
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/mioxin/arb-info/internal/engine"
)

// ParseDelay reads the QA_DELAY_PARTITION value "<partition>:<duration>".
func ParseDelay(spec string) (partition string, d time.Duration, err error) {
	partition, raw, ok := strings.Cut(spec, ":")
	if ok {
		d, err = time.ParseDuration(raw)
	}
	if !ok || partition == "" || err != nil || d <= 0 {
		return "", 0, fmt.Errorf("enginehost: delay %q: want <partition>:<positive duration>", spec)
	}
	return partition, d, nil
}

// DelayPartition wraps a sink so the mutations of one partition reach it
// d later, as if they were stuck on a slow path; the other partitions pass
// straight through. It is the QA_DELAY_PARTITION hook of the coverage
// acceptance, which needs old-epoch messages to land after a handover, and
// is never set in production. A delayed mutation is handed on even after
// its partition was released, as a real late message would be. Order
// within the partition is not guaranteed; a revision overtaken by a newer
// one is fenced by the consumers like any replay. The timers in flight
// are bounded by the partition's mutation rate times d.
func DelayPartition(next Sink, partition string, d time.Duration, logger *slog.Logger) (Sink, error) {
	if next == nil || partition == "" || d <= 0 {
		return nil, errors.New("enginehost: delay needs a sink, a partition and a positive duration")
	}
	if logger == nil {
		logger = slog.Default()
	}
	return &delaySink{next: next, partition: partition, d: d, logger: logger}, nil
}

type delaySink struct {
	next      Sink
	partition string
	d         time.Duration
	logger    *slog.Logger
}

func (s *delaySink) Publish(m engine.Mutation, partition string) error {
	if partition != s.partition {
		return s.next.Publish(m, partition)
	}
	time.AfterFunc(s.d, func() {
		if err := s.next.Publish(m, partition); err != nil {
			s.logger.Error("delayed mutation not published", "partition", partition, "error", err)
		}
	})
	return nil
}
