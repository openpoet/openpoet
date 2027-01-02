package notifications

import (
	"context"
	"crypto/ecdh"
	"crypto/rand"
	"encoding/base64"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"openpoet/internal/database"
)

// testDB is shared by the package: creating one runs every migration, which
// takes most of the test time.
var testDB *database.DB

func TestMain(m *testing.M) {
	os.Exit(func() int {
		dir, err := os.MkdirTemp("", "push")
		if err != nil {
			log.Fatal(err)
		}
		defer os.RemoveAll(dir)
		if testDB, err = database.New(filepath.Join(dir, "push.db")); err != nil {
			log.Fatal(err)
		}
		defer testDB.Close()
		return m.Run()
	}())
}

// newTestPushService starts from a database without subscriptions and barely
// waits between attempts.
func newTestPushService(t *testing.T) *WebPushService {
	t.Helper()
	if _, err := testDB.ExecContext(context.Background(), "DELETE FROM push_subscriptions"); err != nil {
		t.Fatal(err)
	}
	service, err := NewWebPushService(testDB, "dev@example.com")
	if err != nil {
		t.Fatal(err)
	}
	service.delivery.backoff = []time.Duration{time.Millisecond, time.Millisecond}
	return service
}

func testSubscription(t *testing.T, endpoint string) *database.PushSubscription {
	t.Helper()
	key, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return &database.PushSubscription{
		Endpoint: endpoint,
		P256dh:   base64.RawURLEncoding.EncodeToString(key.PublicKey().Bytes()),
		Auth:     base64.RawURLEncoding.EncodeToString(make([]byte, 16)),
	}
}

var testSessions atomic.Int32

// testSession creates a session of its own, which notifications refer to.
func testSession(t *testing.T) string {
	t.Helper()
	ctx := context.Background()
	name := fmt.Sprintf("%s-%d", t.Name(), testSessions.Add(1))
	project := &database.Project{Name: name, Path: "/home/dev/project", Type: "local"}
	if err := testDB.CreateProject(ctx, project); err != nil {
		t.Fatal(err)
	}
	session := &database.Session{ID: name, ProjectID: project.ID, Status: "running"}
	if err := testDB.CreateSession(ctx, session); err != nil {
		t.Fatal(err)
	}
	return session.ID
}
