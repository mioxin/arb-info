package notifyapi

import (
	"context"
	"errors"
	"fmt"
)

// purgeBatch keeps one purge statement well under the operation timeout.
const purgeBatch = 1000

// Housekeep deletes binding tokens that expired or were consumed over a
// day ago, and rules deleted over 30 days ago that no delivery refers to.
// One failing purge does not stop the other. A delivery inserted while the
// rules are purged can fail that statement on its foreign key; the next
// run then leaves the rule alone.
func (a *API) Housekeep(ctx context.Context) error {
	return errors.Join(
		purge(ctx, "binding tokens", a.q.PurgeBindingTokens),
		purge(ctx, "deleted rules", a.q.PurgeDeletedRules),
	)
}

func purge(ctx context.Context, what string, batch func(context.Context, int32) (int64, error)) error {
	for {
		n, err := func() (int64, error) {
			ctx, cancel := context.WithTimeout(ctx, opTimeout)
			defer cancel()
			return batch(ctx, purgeBatch)
		}()
		if err != nil {
			return fmt.Errorf("notifyapi: purge %s: %w", what, err)
		}
		if n < purgeBatch {
			return nil
		}
	}
}
