package treasury

import (
	"context"
	"log"
	"time"

	"github.com/sirfi/payment-engine-v2/internal/platform/db"
)

// reservationCreatedChannel is notified by a trigger on every new
// treasury_address_reservations row (migration 000045).
const reservationCreatedChannel = "treasury_reservation_created"

// ListenForNewReservations wakes w the moment an address is issued, from
// whichever process issued it (cmd/server), via Postgres LISTEN/NOTIFY —
// so watching starts immediately instead of at the next tick. Blocks until
// ctx is canceled; a lost connection is retried, with one extra poll after
// reconnecting in case a notification was missed meanwhile.
func ListenForNewReservations(ctx context.Context, pool *db.Pool, w *Watcher) {
	const retryDelay = 5 * time.Second
	for ctx.Err() == nil {
		if err := listenOnce(ctx, pool, w); err != nil && ctx.Err() == nil {
			log.Printf("treasury: watcher: listen for new addresses: %v (retrying in %s)", err, retryDelay)
			select {
			case <-ctx.Done():
				return
			case <-time.After(retryDelay):
			}
			w.Wake()
		}
	}
}

func listenOnce(ctx context.Context, pool *db.Pool, w *Watcher) error {
	conn, err := pool.Acquire(ctx)
	if err != nil {
		return err
	}
	// A LISTENing connection must never go back to the pool for reuse.
	defer func() {
		_ = conn.Conn().Close(context.Background())
		conn.Release()
	}()

	if _, err := conn.Exec(ctx, "LISTEN "+reservationCreatedChannel); err != nil {
		return err
	}
	log.Printf("treasury: watcher: listening for new deposit addresses")
	for {
		n, err := conn.Conn().WaitForNotification(ctx)
		if err != nil {
			return err
		}
		if n.Channel == reservationCreatedChannel {
			w.Wake()
		}
	}
}
