package config

import "os"

// AccessDev is a second barrier. The lab always creates its own disposable
// database; it never opens the configured application database.
func AccessDev(bind string, port int) bool {
	return os.Getenv("OPENPOET_ACCESS_DEV") == "1" && (bind == "127.0.0.1" || bind == "0.0.0.0") && port == 8080
}
