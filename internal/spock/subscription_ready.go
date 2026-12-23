// internal/spock/subscription_ready.go
package spock

import (
	"context"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// subscriptionCreateMu makes Subscription.Create run one at a time. A
// subscription it creates without a data copy, or enables after populate
// created it disabled, holds it until it replicates.
//
// A new subscription's first step creates its slot on the provider, and from
// Spock 5.1.0 that step first pauses the provider's apply workers. When two
// nodes subscribe to each other at once, each waits for the other's apply
// worker, which is busy with its own first step, for the whole
// spock.pause_timeout (10s by default). Only then are the slots created, and
// changes made on the provider before that, such as a CREATE TABLE, never
// reach the subscriber. Creating subscriptions one at a time keeps every
// pause short. Earlier Spock versions don't pause, and lose nothing by the
// order.
var subscriptionCreateMu sync.Mutex

// subscriptionReadyTimeout bounds the wait for a new subscription without a
// data copy to replicate. Its first step is quick, so this only ends a wait
// on a subscription that can't start, for example one whose provider is down.
const subscriptionReadyTimeout = 5 * time.Minute

const subscriptionReadyPoll = 500 * time.Millisecond

// waitSubscriptionReplicating waits until the subscription's status in
// spock.sub_show_status() is "replicating": its first step is done, so the
// provider's slot and the subscriber's replication origin exist.
func waitSubscriptionReplicating(ctx context.Context, conn *pgxpool.Pool, subName string, timeout time.Duration) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	start := time.Now()
	status := ""
	for {
		err := conn.QueryRow(ctx,
			"SELECT status FROM spock.sub_show_status() WHERE subscription_name = $1",
			subName,
		).Scan(&status)
		if err == nil && status == "replicating" {
			slog.Info("subscription replicating", "sub", subName,
				"waited", time.Since(start).Round(time.Millisecond).String())
			return nil
		}
		if err != nil && ctx.Err() == nil {
			// The worker may not have started yet; keep waiting.
			slog.Debug("check subscription status", "sub", subName, "error", err)
		}

		select {
		case <-ctx.Done():
			return fmt.Errorf("subscription %s not replicating after %s (status %q): %w",
				subName, timeout, status, ctx.Err())
		case <-time.After(subscriptionReadyPoll):
		}
	}
}
