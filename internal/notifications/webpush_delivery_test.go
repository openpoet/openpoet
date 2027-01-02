package notifications

import (
	"bytes"
	"context"
	"log"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"openpoet/internal/database"
)

// answers serves the given statuses in order, repeating the last one.
func answers(t *testing.T, header http.Header, statuses ...int) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := int(calls.Add(1))
		for k, v := range header {
			w.Header()[k] = v
		}
		w.WriteHeader(statuses[min(n, len(statuses))-1])
	}))
	t.Cleanup(server.Close)
	return server, &calls
}

func TestSendRetries(t *testing.T) {
	for _, tc := range []struct {
		name     string
		statuses []int
		calls    int32
		ok       bool
	}{
		{"accepted at once", []int{201}, 1, true},
		{"500 then accepted", []int{500, 201}, 2, true},
		{"429 and 503 then accepted", []int{429, 503, 201}, 3, true},
		{"503 until the attempts end", []int{503}, 3, false},
		{"400 is final", []int{400, 201}, 1, false},
		{"404 is final", []int{404, 201}, 1, false},
		{"410 is final", []int{410, 201}, 1, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server, calls := answers(t, nil, tc.statuses...)
			service := newTestPushService(t)
			err := service.Send(context.Background(), testSubscription(t, server.URL), "title", "body", nil, nil)
			if (err == nil) != tc.ok {
				t.Errorf("err = %v, want success %v", err, tc.ok)
			}
			if got := calls.Load(); got != tc.calls {
				t.Errorf("%d requests, want %d", got, tc.calls)
			}
		})
	}
}

func TestSendDoesNotFollowRedirects(t *testing.T) {
	var followed atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/login" {
			followed.Store(true)
			return
		}
		http.Redirect(w, r, "/login", http.StatusFound)
	}))
	defer server.Close()
	err := newTestPushService(t).Send(context.Background(), testSubscription(t, server.URL+"/send/a"), "title", "body", nil, nil)
	if err == nil || followed.Load() {
		t.Errorf("err = %v, followed = %v, want an error and no second request", err, followed.Load())
	}
}

// Without the database nothing tells what is out of date: the notification
// goes out and the cancel does not.
func TestWantedWhenDatabaseDoesNotAnswer(t *testing.T) {
	push := newTestPushService(t)
	service := NewService(push.db, nil, push)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if !service.pushWanted(ctx, 1) {
		t.Error("the notification was dropped")
	}
	if service.cancelWanted(ctx, "a") {
		t.Error("the cancel was kept")
	}
}

func TestSendRemovesOnlyExpiredSubscription(t *testing.T) {
	ctx := context.Background()
	for status, want := range map[int]int{404: 1, 410: 0} {
		server, _ := answers(t, nil, status)
		service := newTestPushService(t)
		sub := testSubscription(t, server.URL)
		if err := service.Subscribe(ctx, sub.Endpoint, sub.P256dh, sub.Auth); err != nil {
			t.Fatal(err)
		}
		if err := service.Send(ctx, sub, "title", "body", nil, nil); err == nil {
			t.Errorf("status %d: no error", status)
		}
		subs, err := service.db.ListPushSubscriptions(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if len(subs) != want {
			t.Errorf("status %d: %d subscriptions left, want %d", status, len(subs), want)
		}
	}
}

func TestSendHonorsRetryAfter(t *testing.T) {
	server, calls := answers(t, http.Header{"Retry-After": {"1"}}, 429, 201)
	service := newTestPushService(t)
	start := time.Now()
	if err := service.Send(context.Background(), testSubscription(t, server.URL), "title", "body", nil, nil); err != nil {
		t.Fatal(err)
	}
	if waited := time.Since(start); waited < time.Second || calls.Load() != 2 {
		t.Errorf("waited %s over %d requests, want at least 1s over 2", waited, calls.Load())
	}
}

func TestSendDoesNotRetryBeforeALongRetryAfter(t *testing.T) {
	server, calls := answers(t, http.Header{"Retry-After": {"3600"}}, 503, 201)
	service := newTestPushService(t)
	err := service.Send(context.Background(), testSubscription(t, server.URL), "title", "body", nil, nil)
	if err == nil || calls.Load() != 1 {
		t.Errorf("err = %v over %d requests, want an error over 1", err, calls.Load())
	}
}

func TestSendDoesNotRetryInvalidKey(t *testing.T) {
	server, calls := answers(t, nil, 201)
	service := newTestPushService(t)
	service.delivery.backoff = []time.Duration{time.Hour}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	sub := testSubscription(t, server.URL)
	sub.P256dh = "AAAA"
	if err := service.Send(ctx, sub, "title", "body", nil, nil); err == nil || calls.Load() != 0 {
		t.Errorf("err = %v over %d requests, want an error over 0", err, calls.Load())
	}
	if ctx.Err() != nil {
		t.Error("Send waited for a new attempt")
	}
}

func TestSendStopsWhenCallerCancels(t *testing.T) {
	server, calls := answers(t, nil, 503)
	service := newTestPushService(t)
	service.delivery.backoff = []time.Duration{time.Hour}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := service.Send(ctx, testSubscription(t, server.URL), "title", "body", nil, nil); err == nil {
		t.Error("no error")
	}
	if got := calls.Load(); got != 1 {
		t.Errorf("%d requests, want 1", got)
	}
}

func TestParseRetryAfter(t *testing.T) {
	now := time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC)
	for value, want := range map[string]time.Duration{
		"":                              0,
		"soon":                          0,
		"-5":                            0,
		"7":                             7 * time.Second,
		"2147483648":                    2147483648 * time.Second,
		"99999999999999999999999":       math.MaxInt64 / time.Second * time.Second,
		"Fri, 01 Jan 2027 12:00:30 GMT": 30 * time.Second,
		"Fri, 01 Jan 2027 11:00:00 GMT": 0,
	} {
		if got := parseRetryAfter(value, now); got != want {
			t.Errorf("parseRetryAfter(%q) = %s, want %s", value, got, want)
		}
	}
}

// A cancel that fails on one device is logged and still reaches the others,
// and the log never carries the full address of a device.
func TestSendCancelLogsEachFailureAndGoesOn(t *testing.T) {
	ctx := context.Background()
	dead := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		panic(http.ErrAbortHandler) // drops the connection without an answer
	}))
	defer dead.Close()
	refused, refusedCalls := answers(t, nil, 404)
	good, goodCalls := answers(t, nil, 201)
	service := newTestPushService(t)
	secret := strings.Repeat("k", 80)
	for _, base := range []string{dead.URL, refused.URL, good.URL} {
		sub := testSubscription(t, base+"/"+secret)
		if err := service.Subscribe(ctx, sub.Endpoint, sub.P256dh, sub.Auth); err != nil {
			t.Fatal(err)
		}
	}
	var out bytes.Buffer
	defer log.SetOutput(log.Writer())
	log.SetOutput(&out)
	if err := service.SendCancelToAll(ctx, "session", nil); err == nil {
		t.Error("no error")
	}
	if refusedCalls.Load() != 1 || goodCalls.Load() != 1 {
		t.Errorf("requests: %d refused, %d good, want 1 and 1", refusedCalls.Load(), goodCalls.Load())
	}
	if got := strings.Count(out.String(), "[WebPush] Cancel error for "); got != 2 {
		t.Errorf("%d cancel errors logged, want 2:\n%s", got, out.String())
	}
	if !strings.Contains(out.String(), "SendCancelToAll complete: 1/3 sent") {
		t.Errorf("wrong total:\n%s", out.String())
	}
	if strings.Contains(out.String(), secret) {
		t.Errorf("full endpoint in the log:\n%s", out.String())
	}
}

// A message is dropped once it is out of date. Otherwise the retry would bring
// back a notification already read, cover a newer one or, for a cancel, close
// it. The first request answers 503 after the newer event happened.
func TestOutdatedMessageIsNotRetried(t *testing.T) {
	ctx := context.Background()
	otherSession := testSession(t)
	for _, tc := range []struct {
		name  string
		first string // "notify" or "cancel"
		event func(*Service, *database.Notification) error
		calls int32
	}{
		{"read on its own", "notify", func(s *Service, n *database.Notification) error { return s.db.MarkNotificationRead(ctx, n.ID) }, 1},
		{"all read", "notify", func(s *Service, n *database.Notification) error { return s.db.MarkAllNotificationsRead(ctx) }, 1},
		{"session read", "notify", func(s *Service, n *database.Notification) error {
			_, err := s.db.MarkSessionNotificationsRead(ctx, n.SessionID)
			return err
		}, 1},
		{"newer notification, both unread", "notify", func(s *Service, n *database.Notification) error {
			return s.db.CreateNotification(ctx, &database.Notification{SessionID: n.SessionID, Type: "info", Title: "new"})
		}, 1},
		{"newer notification of another session", "notify", func(s *Service, n *database.Notification) error {
			return s.db.CreateNotification(ctx, &database.Notification{SessionID: otherSession, Type: "info", Title: "new"})
		}, 2},
		{"still unread", "notify", func(*Service, *database.Notification) error { return nil }, 2},
		{"cancel, then a new notification", "cancel", func(s *Service, n *database.Notification) error {
			return s.db.CreateNotification(ctx, &database.Notification{SessionID: n.SessionID, Type: "info", Title: "new"})
		}, 1},
		{"cancel, nothing new", "cancel", func(*Service, *database.Notification) error { return nil }, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			push := newTestPushService(t)
			service := NewService(push.db, nil, push)
			n := &database.Notification{SessionID: testSession(t), Type: "info", Title: "title"}
			if err := push.db.CreateNotification(ctx, n); err != nil {
				t.Fatal(err)
			}
			var calls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if calls.Add(1) > 1 {
					w.WriteHeader(http.StatusCreated)
					return
				}
				if err := tc.event(service, n); err != nil {
					t.Error(err)
				}
				w.WriteHeader(http.StatusServiceUnavailable)
			}))
			defer server.Close()
			sub := testSubscription(t, server.URL)
			if err := push.Subscribe(ctx, sub.Endpoint, sub.P256dh, sub.Auth); err != nil {
				t.Fatal(err)
			}
			if tc.first == "notify" {
				wanted := func(ctx context.Context) bool { return service.pushWanted(ctx, n.ID) }
				if err := push.SendToAll(ctx, n.Title, n.Body, nil, wanted); err != nil {
					t.Error(err)
				}
			} else {
				if _, err := push.db.MarkSessionNotificationsRead(ctx, n.SessionID); err != nil {
					t.Fatal(err)
				}
				service.SendCancel(ctx, n.SessionID)
			}
			if got := calls.Load(); got != tc.calls {
				t.Errorf("%d requests, want %d", got, tc.calls)
			}
		})
	}
}

// freezingProxy forwards TCP until freeze: then the open connections stay up
// and carry nothing, as when the network changes under them. New connections
// work.
type freezingProxy struct {
	listener net.Listener
	target   string
	mu       sync.Mutex
	frozen   *atomic.Bool // shared by the connections opened since the last freeze
	conns    atomic.Int32
}

func newFreezingProxy(t *testing.T, target string) *freezingProxy {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	p := &freezingProxy{listener: listener, target: target, frozen: &atomic.Bool{}}
	t.Cleanup(func() { listener.Close() })
	go func() {
		for {
			client, err := listener.Accept()
			if err != nil {
				return
			}
			server, err := net.Dial("tcp", target)
			if err != nil {
				client.Close()
				continue
			}
			p.conns.Add(1)
			p.mu.Lock()
			frozen := p.frozen
			p.mu.Unlock()
			go pipe(server, client, frozen)
			go pipe(client, server, frozen)
		}
	}()
	return p
}

func pipe(dst, src net.Conn, frozen *atomic.Bool) {
	defer dst.Close()
	buf := make([]byte, 32<<10)
	for {
		n, err := src.Read(buf)
		if err != nil {
			return
		}
		if frozen.Load() {
			continue // swallowed: neither delivered nor refused
		}
		if _, err := dst.Write(buf[:n]); err != nil {
			return
		}
	}
}

func (p *freezingProxy) freeze() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.frozen.Store(true)
	p.frozen = &atomic.Bool{}
}

// The failure seen in production: all sends share one HTTP/2 connection and
// the network changes under it. The message has to go out on a new one.
func TestSendLeavesDeadHTTP2Connection(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.ProtoMajor != 2 {
			t.Errorf("request over %s, want HTTP/2", r.Proto)
		}
		calls.Add(1)
		w.WriteHeader(http.StatusCreated)
	}))
	server.EnableHTTP2 = true
	server.StartTLS()
	defer server.Close()
	proxy := newFreezingProxy(t, server.Listener.Addr().String())

	service := newTestPushService(t)
	client := newPushClient(500*time.Millisecond, 500*time.Millisecond)
	client.Transport.(*http.Transport).TLSClientConfig = server.Client().Transport.(*http.Transport).TLSClientConfig.Clone()
	service.delivery.client = client
	sub := testSubscription(t, "https://"+proxy.listener.Addr().String()+"/send/a")
	for i := 0; i < 2; i++ {
		if err := service.Send(context.Background(), sub, "title", "body", nil, nil); err != nil {
			t.Fatal(err)
		}
	}
	if got := proxy.conns.Load(); got != 1 {
		t.Fatalf("%d connections before the freeze, want 1 shared", got)
	}

	proxy.freeze()
	start := time.Now()
	if err := service.Send(context.Background(), sub, "title", "body", nil, nil); err != nil {
		t.Fatal(err)
	}
	if took := time.Since(start); took >= service.delivery.attemptTimeout {
		t.Errorf("took %s: the health check did not drop the connection", took)
	}
	if got := calls.Load(); got != 3 {
		t.Errorf("%d messages delivered, want 3", got)
	}
}
