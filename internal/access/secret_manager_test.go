package access

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"hash/crc32"
	"log"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"sync/atomic"
	"testing"
	"time"
)

type localRoundTrip func(*http.Request) (*http.Response, error)

func (f localRoundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

const pilotName = "projects/123456/secrets/openpoet-pilot-codex-version/versions/7"

func fakeManager(t *testing.T, handler http.HandlerFunc) *SecretManagerVault {
	t.Helper()
	s := httptest.NewTLSServer(handler)
	t.Cleanup(s.Close)
	target, err := url.Parse(s.URL)
	check(t, err)
	transport := localRoundTrip(func(r *http.Request) (*http.Response, error) {
		if r.Method != "GET" || r.URL.String() != "https://secretmanager.googleapis.com/v1/"+pilotName+":access" || r.Body != nil {
			t.Error("unexpected secret request")
			return nil, ErrDenied
		}
		local := r.Clone(r.Context())
		local.URL.Host, local.Host = target.Host, target.Host
		return s.Client().Transport.RoundTrip(local)
	})
	v, err := NewSecretManagerVault(transport, "123456", "7", time.Now().Add(time.Hour))
	check(t, err)
	return v
}

func envelope(name string, p []byte) []byte {
	return fmt.Appendf(nil, `{"name":"%s","payload":{"data":"%s","dataCrc32c":"%d"}}`, name, base64.StdEncoding.EncodeToString(p), crc32.Checksum(p, crc32.MakeTable(crc32.Castagnoli)))
}

func TestSecretManagerPinAndWipe(t *testing.T) {
	p := []byte(rand.Text())
	var reads atomic.Int32
	v := fakeManager(t, func(w http.ResponseWriter, r *http.Request) {
		reads.Add(1)
		w.Write(envelope(pilotName, p))
	})
	for _, invalid := range []string{"latest", "0", "-1", "+3", "07", "7:access", "7/../8", ""} {
		_, err := NewSecretManagerVault(v.transport, "123456", invalid, v.expires)
		expect(t, err, ErrDenied)
		_, err = NewSecretManagerVault(v.transport, invalid, "7", v.expires)
		expect(t, err, ErrDenied)
	}
	ctx := t.Context()
	reject := func([]byte) error { t.Fatal("unauthorized callback"); return nil }
	expect(t, v.With(ctx, "gsm:123456:openpoet-pilot-codex-version:8", reject), ErrDenied)
	expired := *v
	expired.expires = time.Now().Add(-time.Second)
	expect(t, expired.With(ctx, v.Handle(), reject), ErrUnavailable)
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	expect(t, v.With(cancelled, v.Handle(), reject), ErrUnavailable)
	if reads.Load() != 0 || !valid(v.Handle()) {
		t.Fatal("invalid reference or unnecessary request")
	}
	for i, want := range []error{nil, ErrDenied, ErrUnavailable, ErrUnavailable} {
		var borrowed []byte
		err := v.With(ctx, v.Handle(), func(b []byte) error {
			borrowed = b
			if !bytes.Equal(b, p) {
				t.Fatal("incorrect material")
			}
			switch i {
			case 2:
				return errors.New(string(b))
			case 3:
				panic(string(b))
			}
			return want
		})
		if err != want || len(borrowed) != len(p) || !bytes.Equal(borrowed, make([]byte, len(p))) {
			t.Fatal("unsafe error or borrowed bytes retained")
		}
	}
	if reads.Load() != 4 {
		t.Fatal("cached payload")
	}
}

func TestSecretManagerFailures(t *testing.T) {
	p := []byte(rand.Text())
	for _, tc := range []struct {
		name string
		code int
		body []byte
		want error
	}{
		{"permission", 403, p, ErrDenied},
		{"missing", 404, p, ErrUnavailable},
		{"disabled", 400, []byte(`{"error":{"status":"FAILED_PRECONDITION"}}`), ErrUnavailable},
		{"redirect", 302, p, ErrUnavailable},
		{"otherVersion", 200, envelope(pilotName+"1", p), ErrUnavailable},
		{"checksum", 200, bytes.Replace(envelope(pilotName, p), []byte("dataCrc32c"), []byte("unknown"), 1), ErrUnavailable},
		{"corrupt", 200, bytes.Replace(envelope(pilotName, p), []byte(base64.StdEncoding.EncodeToString(p)), []byte("AQID"), 1), ErrUnavailable},
		{"malformed", 200, []byte(`{"payload":{"data":"AAAA!!!!"}}`), ErrUnavailable},
		{"empty", 200, envelope(pilotName, nil), ErrUnavailable},
		{"oversize", 200, envelope(pilotName, make([]byte, 65537)), ErrUnavailable},
		{"largeEnvelope", 200, append(envelope(pilotName, p), bytes.Repeat([]byte(" "), 100000)...), ErrUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			v := fakeManager(t, func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Location", "/elsewhere")
				w.WriteHeader(tc.code)
				w.Write(tc.body)
			})
			if v.With(t.Context(), v.Handle(), func([]byte) error { t.Fatal("unexpected callback"); return nil }) != tc.want {
				t.Fatal("unexpected or unsanitized error")
			}
		})
	}
}

func TestSecretManagerTimeout(t *testing.T) {
	started := make(chan struct{})
	v := fakeManager(t, func(w http.ResponseWriter, r *http.Request) {
		close(started)
		w.WriteHeader(200)
		w.(http.Flusher).Flush()
		select {
		case <-r.Context().Done():
		case <-time.After(5 * time.Second):
		}
	})
	v.timeout = 300 * time.Millisecond
	start := time.Now()
	err := v.With(t.Context(), v.Handle(), func([]byte) error { t.Fatal("unexpected callback"); return nil })
	select {
	case <-started:
	default:
		t.Fatal("server not reached")
	}
	if err != ErrUnavailable || time.Since(start) > 3*time.Second {
		t.Fatal("timeout not enforced")
	}
}

func TestSecretManagerBrokerNoDisclosure(t *testing.T) {
	f := setup(t)
	u := f.pilot(t)
	ctx := t.Context()
	p := []byte(rand.Text())
	var logs bytes.Buffer
	old := log.Writer()
	log.SetOutput(&logs)
	defer log.SetOutput(old)
	checkClean := func(where string, data []byte) {
		t.Helper()
		if bytes.Contains(data, p) || bytes.Contains(data, []byte(base64.StdEncoding.EncodeToString(p))) {
			t.Fatalf("material in %s", where)
		}
	}
	var reads atomic.Int32
	v := fakeManager(t, func(w http.ResponseWriter, r *http.Request) {
		if reads.Add(1) == 2 {
			w.WriteHeader(http.StatusForbidden)
			w.Write(p)
			return
		}
		w.Write(envelope(pilotName, p))
	})
	_, err := f.db.Exec("UPDATE access_versions SET handle=? WHERE handle='v1'", v.Handle())
	check(t, err)
	f.vault = v
	calls := 0
	f.executor = probeFunc(func(_ context.Context, _ Destination, b []byte) (string, error) {
		if !bytes.Equal(b, p) {
			t.Fatal("incorrect probe input")
		}
		calls++
		if calls > 1 {
			return string(b), errors.New(string(b))
		}
		return "1.2.3", nil
	})
	for i, want := range []error{nil, ErrDenied, ErrUnavailable, ErrUnavailable} {
		if i == 3 {
			v.transport = localRoundTrip(func(*http.Request) (*http.Response, error) { return nil, errors.New(string(p)) })
		}
		u.RequestID = fmt.Sprintf("probe%d", i)
		receipt, err := f.Use(ctx, f.id, u)
		if err != nil {
			checkClean("error", []byte(err.Error()))
		}
		if err != want || receipt.ID == "" || (i == 0 && receipt.Result != "1.2.3") || (i > 0 && receipt.State != "failed") {
			t.Fatal("unexpected probe outcome")
		}
		events, e := f.History(ctx, "owner", 0)
		check(t, e)
		found := false
		for _, event := range events {
			if event.UseID == receipt.ID && event.Kind == receipt.State {
				found = true
			}
		}
		if !found {
			t.Fatal("missing audited outcome")
		}
		out, e := json.Marshal([]any{events, receipt})
		check(t, e)
		checkClean("history or receipt", out)
	}
	if reads.Load() != 3 || calls != 2 {
		t.Fatal("unexpected read or dispatch count")
	}
	checkClean("logs", logs.Bytes())
	for _, suffix := range []string{"", "-wal", "-shm"} {
		data, err := os.ReadFile(f.path + suffix)
		if suffix != "" && os.IsNotExist(err) {
			continue
		}
		check(t, err)
		checkClean("SQLite", data)
	}
}
