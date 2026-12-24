package main

import (
	"context"
	"net/http"
	"os"
	"time"

	"github.com/go-chi/chi/v5"
	"openpoet/internal/access"
	"openpoet/internal/config"
	"openpoet/internal/database"
	"openpoet/internal/handlers"
)

// These capabilities belong to the trusted installation. Configuration can
// select a provider, never supply a caller, private key or arbitrary endpoint.
type pilotDependencies struct {
	transport    http.RoundTripper
	authenticate access.Authenticate
	executor     access.Executor
}

type pilotInstaller func(context.Context) (pilotDependencies, error)

func mountAccess(ctx context.Context, r chi.Router, db *database.DB, bind string, port int, install pilotInstaller) (func(), error) {
	if !config.AccessDev(bind, port) {
		return nil, nil
	}
	mount := func(h http.Handler) {
		r.Handle("/api/access/*", http.StripPrefix("/api/access", h))
	}
	switch os.Getenv("OPENPOET_ACCESS_MODE") {
	case "off":
		return nil, nil
	case "", "lab":
		lab, err := access.NewLab(ctx)
		if err != nil {
			return nil, access.ErrUnavailable
		}
		mount(handlers.AccessLab(lab))
		return lab.Close, nil
	case "secret-manager":
		expires, err := time.Parse(time.RFC3339, os.Getenv("OPENPOET_ACCESS_EXPIRES_AT"))
		if err != nil || !time.Now().Before(expires) || db == nil || install == nil {
			return nil, access.ErrUnavailable
		}
		deps, err := install(ctx)
		if err != nil || deps.authenticate == nil || deps.executor == nil {
			return nil, access.ErrUnavailable
		}
		vault, err := access.NewSecretManagerVault(deps.transport, os.Getenv("OPENPOET_ACCESS_PROJECT_NUMBER"), os.Getenv("OPENPOET_ACCESS_VERSION"), expires)
		if err != nil {
			return nil, access.ErrUnavailable
		}
		broker := access.NewWithConnectors(db, vault, nil, access.Connectors{Executor: deps.executor})
		mount(access.NewHandler(broker, deps.authenticate))
		return nil, nil
	default:
		return nil, access.ErrUnavailable
	}
}
