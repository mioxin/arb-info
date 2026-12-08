package book

import "fmt"

// NewEpoch switches the connection generation after a reconnect: the old
// generation's buffered events and source metadata are dropped, and the
// book stays invalid until the new stream's snapshot bridges. Retired
// generation ids are never reusable, so a delayed delivery from an old
// stream can never become current again.
func (b *Book) NewEpoch(epoch string) error {
	if epoch == "" || epoch == b.cfg.Epoch || b.retiredEpochs[epoch] {
		return fmt.Errorf("book: epoch %q is not a new generation", epoch)
	}
	b.retiredEpochs[b.cfg.Epoch] = true
	b.cfg.Epoch = epoch
	b.sides["bids"] = map[string]Level{}
	b.sides["asks"] = map[string]Level{}
	b.lastUpdateID = 0
	b.lastSeqKey = ""
	b.lastEventMS = 0
	b.lastReceivedMS = 0
	return b.invalidate("epoch_change")
}

// requireOwnership rejects unlabeled deliveries once the stream has used
// more than one generation: in a mixed journal an unlabeled event has no
// provable owner, so it is an error rather than a guess. A single-
// generation stream keeps accepting unlabeled events.
func (b *Book) requireOwnership(epoch string) error {
	if len(b.retiredEpochs) > 0 && epoch == "" {
		return fmt.Errorf("book: unlabeled delivery after an epoch switch")
	}
	return nil
}
