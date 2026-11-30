package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"sort"
	"strings"
	"sync"
	"time"
)

// emailSender is the narrow slice of notification.EmailProvider the
// alerter needs — the same Resend adapter cmd/server's ops alerts use, so
// no second email integration is built.
type emailSender interface {
	Send(ctx context.Context, to, subject, body string) error
}

// quidaxFailure is one failed Quidax call, plus what the fallback did.
type quidaxFailure struct {
	At       time.Time
	Market   string
	Reason   string
	Fallback string
}

const (
	maxBufferedFailures = 500
	alertSendTimeout    = 15 * time.Second
)

// failureAlerter emails Quidax failures as a digest, at most once per
// window — a port of v1's quidax-failure-alerts.ts. The first failure after
// a quiet period goes out immediately; later ones wait for the window to
// close and go out together. Record never blocks or fails the fetch path:
// sending happens on its own timer goroutine, and a failed send puts the
// failures back for the next window.
//
// Recipients are resolved at send time, not construction time, so a change
// to rate_settings.alert_emails (PATCH /v2/admin/rates/{fiat}/settings)
// applies to the very next digest without restarting this service.
type failureAlerter struct {
	sender     emailSender // nil = alerts disabled (failures are still logged)
	recipients recipientsFunc
	window     time.Duration
	env        string

	mu       sync.Mutex
	buffer   []quidaxFailure
	dropped  int
	lastSent time.Time
	timer    *time.Timer
	timerGen uint64 // identifies the live timer, so a stale callback can't clear a newer one
}

// recipientsFunc returns who a digest goes to right now.
type recipientsFunc func(ctx context.Context) ([]string, error)

// staticRecipients is a recipientsFunc with a fixed list.
func staticRecipients(to ...string) recipientsFunc {
	return func(context.Context) ([]string, error) { return to, nil }
}

func newFailureAlerter(sender emailSender, recipients recipientsFunc, window time.Duration, env string) *failureAlerter {
	if window <= 0 {
		window = 5 * time.Minute
	}
	return &failureAlerter{sender: sender, recipients: recipients, window: window, env: env}
}

func (a *failureAlerter) enabled() bool { return a.sender != nil && a.recipients != nil }

// Record logs a failed Quidax call and queues it for the next digest.
func (a *failureAlerter) Record(f quidaxFailure) {
	if f.At.IsZero() {
		f.At = time.Now()
	}
	log.Printf("ratefetcher: quidax %s failed: %s | fallback: %s", f.Market, f.Reason, f.Fallback)
	if !a.enabled() {
		return
	}

	a.mu.Lock()
	defer a.mu.Unlock()
	a.buffer = append(a.buffer, f)
	a.trimLocked()
	a.scheduleLocked()
}

func (a *failureAlerter) trimLocked() {
	if over := len(a.buffer) - maxBufferedFailures; over > 0 {
		a.dropped += over
		a.buffer = a.buffer[over:]
	}
}

func (a *failureAlerter) scheduleLocked() {
	if a.timer != nil || len(a.buffer) == 0 {
		return
	}
	delay := max(time.Until(a.lastSent.Add(a.window)), 0)
	a.timerGen++
	gen := a.timerGen
	a.timer = time.AfterFunc(delay, func() {
		a.mu.Lock()
		if a.timerGen != gen {
			a.mu.Unlock()
			return // superseded by a manual Flush or a reschedule
		}
		a.timer = nil
		a.mu.Unlock()

		ctx, cancel := context.WithTimeout(context.Background(), alertSendTimeout)
		defer cancel()
		a.flush(ctx, true)
	})
}

// Flush sends any buffered failures now — called on shutdown so a failure
// recorded just before SIGTERM still reaches the inbox.
func (a *failureAlerter) Flush(ctx context.Context) {
	a.flush(ctx, false)
}

func (a *failureAlerter) flush(ctx context.Context, fromTimer bool) {
	a.mu.Lock()
	if !fromTimer && a.timer != nil {
		a.timer.Stop()
		a.timer = nil
		a.timerGen++
	}
	failures, dropped := a.buffer, a.dropped
	a.buffer, a.dropped = nil, 0
	a.mu.Unlock()

	if len(failures) == 0 || !a.enabled() {
		return
	}

	err := a.send(ctx, failures, dropped)

	a.mu.Lock()
	defer a.mu.Unlock()
	a.lastSent = time.Now() // on failure too: back off a full window before retrying
	if errors.Is(err, errNoRecipients) {
		log.Printf("ratefetcher: %d quidax failure(s) not emailed: no alert recipients configured (rate_settings.alert_emails or RATE_ALERT_EMAIL)", len(failures))
		return
	}
	if err != nil {
		log.Printf("ratefetcher: could not send quidax failure digest: %v", err)
		a.buffer = append(failures, a.buffer...)
		a.dropped += dropped
		a.trimLocked()
		if fromTimer {
			a.scheduleLocked()
		}
		return
	}
	log.Printf("ratefetcher: sent quidax failure digest (%d failure(s))", len(failures))
}

var errNoRecipients = errors.New("no alert recipients")

// send emails the digest to every current recipient. It counts as sent if
// at least one recipient got it — re-queueing after a partial success would
// email the same failures twice to whoever already received them.
func (a *failureAlerter) send(ctx context.Context, failures []quidaxFailure, dropped int) error {
	to, err := a.recipients(ctx)
	if err != nil {
		return fmt.Errorf("resolve alert recipients: %w", err)
	}
	if len(to) == 0 {
		return errNoRecipients
	}

	subject, body := buildDigest(failures, dropped, a.env)
	var errs []error
	for _, addr := range to {
		if err := a.sender.Send(ctx, addr, subject, body); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", addr, err))
		}
	}
	if len(errs) == len(to) {
		return errors.Join(errs...)
	}
	for _, e := range errs {
		log.Printf("ratefetcher: quidax failure digest not delivered to %v", e)
	}
	return nil
}

func buildDigest(failures []quidaxFailure, dropped int, env string) (subject, body string) {
	marketSet := map[string]bool{}
	for _, f := range failures {
		marketSet[f.Market] = true
	}
	markets := make([]string, 0, len(marketSet))
	for m := range marketSet {
		markets = append(markets, m)
	}
	sort.Strings(markets)

	subject = fmt.Sprintf("[2Settle] Quidax rate API failed %dx (%s)", len(failures), strings.Join(markets, ", "))

	var b strings.Builder
	fmt.Fprintf(&b, "%d Quidax rate API call(s) failed since the last digest.\n", len(failures))
	if dropped > 0 {
		fmt.Fprintf(&b, "%d older failure(s) were dropped because the buffer was full.\n", dropped)
	}
	b.WriteString("\n")
	for _, f := range failures {
		fmt.Fprintf(&b, "%s  %s\n  Reason:   %s\n  Fallback: %s\n\n", f.At.UTC().Format(time.RFC3339), f.Market, f.Reason, f.Fallback)
	}
	host, _ := os.Hostname()
	fmt.Fprintf(&b, "Service: ratefetcher (payment-engine-v2)\nEnvironment: %s\nHost: %s (pid %d)\n", env, host, os.Getpid())
	return subject, b.String()
}
