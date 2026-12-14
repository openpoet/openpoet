package session

import (
	"log"
	"os"

	"openpoet/internal/database"
)

// prepareAntigravityTempDir gives a local agy process its own TMPDIR: the
// agy bundle unpacks a large runtime there on every launch and a killed
// process leaves it behind (t3code 8c18b5bb21). Removed when the session ends.
func prepareAntigravityTempDir(backend BackendStrategy, sessionID string, envVars map[string]string) {
	if backend == nil || backend.Type() != BackendAntigravity || envVars == nil {
		return
	}
	dir := antigravityTempDir(sessionID)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		log.Printf("[antigravity] session %s: temp dir: %v", sessionID, err)
		return
	}
	envVars["TMPDIR"] = dir
}

func cleanupAntigravityTempDir(sess *database.Session, sessionID string) {
	if sess == nil || BackendType(sess.Backend) != BackendAntigravity {
		return
	}
	if err := os.RemoveAll(antigravityTempDir(sessionID)); err != nil {
		log.Printf("[antigravity] session %s: remove temp dir: %v", sessionID, err)
	}
}
