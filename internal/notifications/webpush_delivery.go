package notifications

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"openpoet/internal/database"

	webpush "github.com/SherClockHolmes/webpush-go"
)

// pushDelivery holds the limits of one delivery. Devices are served one after
// the other, so these limits also bound how long a failing device holds back
// the next ones: with the defaults, 33s when it does not answer (three
// attempts and the waits between them) and 60s at worst, when each answer
// takes the whole attempt and asks for the longest accepted wait. The checks
// for outdated messages come on top: milliseconds normally, 10s (five checks of
// pushDBTimeout) if the database does not answer either.
type pushDelivery struct {
	client         webpush.HTTPClient
	attemptTimeout time.Duration   // one request, from dial to response
	backoff        []time.Duration // wait before each new attempt; its length is the number of retries
	maxRetryAfter  time.Duration   // a server asking for more than this is not retried
}

func defaultPushDelivery() pushDelivery {
	return pushDelivery{
		// The health check has to give up on a dead connection before the
		// attempt times out (4s + 4s < 10s). Otherwise the new attempt would
		// take the same dead connection from the pool.
		client:         newPushClient(4*time.Second, 4*time.Second),
		attemptTimeout: 10 * time.Second,
		backoff:        []time.Duration{1 * time.Second, 2 * time.Second},
		maxRetryAfter:  15 * time.Second,
	}
}

// newPushClient returns a client with its own connection pool that drops
// HTTP/2 connections nobody answers on. Push services speak HTTP/2, where all
// sends share one connection; when the network changes under it, only the
// kernel's TCP timeout (about 16 minutes) would end it.
func newPushClient(pingAfter, pingTimeout time.Duration) *http.Client {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.HTTP2 = &http.HTTP2Config{
		SendPingTimeout:  pingAfter,
		PingTimeout:      pingTimeout,
		WriteByteTimeout: pingAfter + pingTimeout,
	}
	return &http.Client{
		Transport: transport,
		// A redirect followed as GET would count another page as a delivery.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

// errNotWanted means the message was not sent, or not sent again, because it
// is out of date. A device shows one notification per session, so a late
// message would undo the newer one: bring back a notification already read,
// cover a newer one or, for a cancel, close it.
var errNotWanted = errors.New("message no longer wanted")

// deliver sends one encrypted payload to one subscription, retrying network
// errors, 429 and 5xx. Before each attempt it asks wanted, and returns
// errNotWanted when the answer is no; nil means always wanted. It removes the subscription on 410. A nil error means the push service accepted the message.
func (s *WebPushService) deliver(ctx context.Context, sub *database.PushSubscription, payload []byte, ttl int, wanted func(context.Context) bool) error {
	if wanted == nil {
		wanted = func(context.Context) bool { return true }
	}
	endpoint := shortEndpoint(sub.Endpoint)
	for attempt := 0; ; attempt++ {
		if !wanted(ctx) {
			log.Printf("[WebPush] Skipping %s: %v", endpoint, errNotWanted)
			return errNotWanted
		}
		status, retryAfter, err := s.attempt(ctx, sub, payload, ttl)
		if err == nil {
			log.Printf("[WebPush] Response status: %d for %s", status, endpoint)
		}

		var reason string
		switch {
		case err != nil:
			err = hideEndpoint(err, endpoint)
			if ctx.Err() != nil || !isNetworkError(err) {
				return fmt.Errorf("failed to send notification: %w", err)
			}
			reason = err.Error()
			err = fmt.Errorf("failed to send notification: %w", err)
		case status == http.StatusGone:
			log.Printf("[WebPush] Subscription expired (410), removing: %s", endpoint)
			ctx, cancel := context.WithTimeout(ctx, pushDBTimeout)
			defer cancel()
			if err := s.db.DeletePushSubscription(ctx, sub.Endpoint); err != nil {
				log.Printf("[WebPush] Failed to remove expired subscription: %v", err)
			}
			return errors.New("subscription expired")
		case status == http.StatusTooManyRequests || status >= 500 && status < 600:
			reason = fmt.Sprintf("status %d", status)
			err = fmt.Errorf("push notification failed with status %d", status)
		case status >= 200 && status < 300:
			return nil
		default:
			return fmt.Errorf("push notification failed with status %d", status)
		}

		if attempt >= len(s.delivery.backoff) {
			return err
		}
		if retryAfter > s.delivery.maxRetryAfter {
			return fmt.Errorf("%w (server asked to wait %s, not retrying)", err, retryAfter)
		}
		if !wanted(ctx) { // no point in waiting
			log.Printf("[WebPush] Attempt %d for %s: %s; not retrying: %v", attempt+1, endpoint, reason, errNotWanted)
			return errNotWanted
		}
		wait := max(s.delivery.backoff[attempt], retryAfter)
		log.Printf("[WebPush] Attempt %d of %d for %s: %s; next in %s", attempt+1, len(s.delivery.backoff)+1, endpoint, reason, wait)
		select {
		case <-time.After(wait):
		case <-ctx.Done():
			return err
		}
	}
}

// attempt makes one request, bounded by attemptTimeout.
func (s *WebPushService) attempt(ctx context.Context, sub *database.PushSubscription, payload []byte, ttl int) (status int, retryAfter time.Duration, err error) {
	ctx, cancel := context.WithTimeout(ctx, s.delivery.attemptTimeout)
	defer cancel()
	resp, err := webpush.SendNotificationWithContext(ctx, payload, &webpush.Subscription{
		Endpoint: sub.Endpoint,
		Keys:     webpush.Keys{P256dh: sub.P256dh, Auth: sub.Auth},
	}, &webpush.Options{
		HTTPClient:      s.delivery.client,
		Subscriber:      s.vapidEmail,
		VAPIDPublicKey:  s.publicKey,
		VAPIDPrivateKey: s.privateKey,
		TTL:             ttl,
	})
	if err != nil {
		return 0, 0, err
	}
	defer resp.Body.Close()
	retryAfter = parseRetryAfter(resp.Header.Get("Retry-After"), time.Now())
	// Read the short answer so the connection can be reused. The status is
	// already known: a failure here does not change the outcome.
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
	return resp.StatusCode, retryAfter, nil
}

// isNetworkError tells a request that failed on the way from one that could
// not be built (bad subscription key or address), which fails the same way
// every time.
func isNetworkError(err error) bool {
	var urlErr *url.Error
	return errors.As(err, &urlErr) && urlErr.Op != "parse"
}

// hideEndpoint shortens the address net/http puts in its errors: the full
// endpoint identifies a device and these errors go to the log.
func hideEndpoint(err error, short string) error {
	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		return &url.Error{Op: urlErr.Op, URL: short, Err: urlErr.Err}
	}
	return err
}

func shortEndpoint(endpoint string) string {
	if len(endpoint) > 60 {
		return endpoint[:60] + "..."
	}
	return endpoint
}

// parseRetryAfter reads both forms of the header: seconds and HTTP date.
// Absent, invalid or past values give zero; a number too large to represent
// gives the longest wait.
func parseRetryAfter(value string, now time.Time) time.Duration {
	value = strings.TrimSpace(value)
	const longest = uint64(math.MaxInt64 / time.Second)
	if seconds, err := strconv.ParseUint(value, 10, 64); err == nil || errors.Is(err, strconv.ErrRange) {
		return time.Duration(min(seconds, longest)) * time.Second
	}
	if at, err := http.ParseTime(value); err == nil {
		return max(0, at.Sub(now))
	}
	return 0
}
