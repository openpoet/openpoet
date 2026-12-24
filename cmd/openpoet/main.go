package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"

	"openpoet/internal/access"
	"openpoet/internal/acpagent"
	"openpoet/internal/application"
	"openpoet/internal/automation"
	"openpoet/internal/benchmark"
	"openpoet/internal/brain"
	"openpoet/internal/config"
	"openpoet/internal/configsync"
	"openpoet/internal/coordinator"
	"openpoet/internal/database"
	"openpoet/internal/devboxpublish"
	"openpoet/internal/handlers"
	"openpoet/internal/llm"
	"openpoet/internal/mcp"
	"openpoet/internal/monitoring"
	"openpoet/internal/notifications"
	"openpoet/internal/providerbridge"
	"openpoet/internal/security"
	"openpoet/internal/session"
	"openpoet/internal/sshauth"
	"openpoet/internal/tunnel"
	"openpoet/internal/updater"
	"openpoet/internal/voice"
	"openpoet/internal/websocket"
	"openpoet/web"
)

// Build-time variables injected via -ldflags
var BuildVersion = "dev"
var DefaultRelayURL = ""   // e.g., "wss://tunnel-connect.openpoet.ai/"
var DebugDefault = "false" // Overridden to "true" via ldflags in dev builds

// debugResponseWriter wraps http.ResponseWriter to capture status and size for logging
type debugResponseWriter struct {
	http.ResponseWriter
	path         string
	statusCode   int
	bytesWritten int
	wroteHeader  bool
}

func (dw *debugResponseWriter) WriteHeader(code int) {
	dw.statusCode = code
	dw.wroteHeader = true
	dw.ResponseWriter.WriteHeader(code)
}

func (dw *debugResponseWriter) Write(b []byte) (int, error) {
	if !dw.wroteHeader {
		dw.statusCode = 200
		dw.wroteHeader = true
	}
	// Log first 100 bytes of response for JS/CSS files to detect if HTML is being served
	if dw.bytesWritten == 0 && (strings.HasSuffix(dw.path, ".js") || strings.HasSuffix(dw.path, ".css") || strings.Contains(dw.path, ".js?") || strings.Contains(dw.path, ".css?")) {
		snippet := string(b)
		if len(snippet) > 100 {
			snippet = snippet[:100]
		}
		log.Printf("[DEBUG-BODY] %s first100=%q", dw.path, snippet)
	}
	n, err := dw.ResponseWriter.Write(b)
	dw.bytesWritten += n
	return n, err
}

func main() {
	// Strip Claude Code marker env vars so Go SDK subprocesses are not rejected
	// as "nested sessions" when OpenPoet itself was launched from Claude Code.
	os.Unsetenv("CLAUDECODE")
	os.Unsetenv("CLAUDE_CODE_ENTRYPOINT")

	// Handle version subcommand before flag parsing
	if len(os.Args) > 1 && (os.Args[1] == "version" || os.Args[1] == "--version") {
		fmt.Printf("openpoet %s\n", BuildVersion)
		os.Exit(0)
	}

	// Handle mcp-serve subcommand before flag parsing
	if len(os.Args) > 1 && os.Args[1] == "mcp-serve" {
		// Parse CLI args for session-id and api-url.
		// CLI args are more reliable than env vars because not all MCP clients
		// pass the "env" field from the MCP config to subprocesses.
		for i := 2; i < len(os.Args); i++ {
			switch os.Args[i] {
			case "--session-id":
				if i+1 < len(os.Args) {
					os.Setenv("OPENPOET_SESSION_ID", os.Args[i+1])
					i++
				}
			case "--api-url":
				if i+1 < len(os.Args) {
					os.Setenv("OPENPOET_API_URL", os.Args[i+1])
					i++
				}
			case "--session-token":
				if i+1 < len(os.Args) {
					os.Setenv("OPENPOET_SESSION_TOKEN", os.Args[i+1])
					i++
				}
			}
		}
		apiURL := os.Getenv("OPENPOET_API_URL")
		if apiURL == "" {
			apiURL = "http://localhost:8080"
		}
		mcp.Serve(apiURL)
		return
	}

	// Handle mcp-exec subcommand — starts one MCP server of the current
	// session from its environment (Antigravity's shared mcp_config.json).
	if len(os.Args) > 1 && os.Args[1] == "mcp-exec" {
		os.Exit(mcp.RunExec(os.Args[2:]))
	}

	// Handle cli subcommand before flag parsing — exposes MCP tools via bash
	if len(os.Args) > 1 && os.Args[1] == "cli" {
		mcp.RunCLI(os.Args[2:])
		return
	}

	// Handle benchmark subcommand before flag parsing
	if len(os.Args) > 1 && os.Args[1] == "benchmark" {
		benchmark.RunCLI(os.Args[2:])
		return
	}

	// Handle acp-agent subcommand — Copilot ACP bridge (formerly a separate binary)
	if len(os.Args) > 1 && os.Args[1] == "acp-agent" {
		acpagent.Run(os.Args[2:])
		return
	}

	// Parse command line flags
	bind := flag.String("bind", "", "Address to bind (default: localhost, use 0.0.0.0 for all interfaces)")
	port := flag.Int("port", 0, "Port to listen on (default: 8080)")
	dbPath := flag.String("db", "", "Database path (default: openpoet.db)")
	openaiKey := flag.String("openai-key", "", "OpenAI API key for voice transcription")
	mcpHTTP := flag.Bool("mcp-http", false, "Enable MCP HTTP endpoint at /mcp")
	debugFlag := flag.Bool("debug", DebugDefault == "true", "Enable debug logging")
	flag.Parse()

	if *debugFlag {
		log.Printf("Debug mode enabled (pass -debug=false to disable)")
	}

	// Load configuration
	cfg := config.Load()

	// Override with command line flags
	if *bind != "" {
		cfg.Bind = *bind
	}
	if *port != 0 {
		cfg.Port = *port
	}
	if *dbPath != "" {
		cfg.DBPath = *dbPath
	}
	if *openaiKey != "" {
		cfg.OpenAIKey = *openaiKey
	}

	// Error monitoring: every log line also goes through the tap, which
	// classifies it; alerts are published as platform.alert.* events on the
	// automation feed (read by myLifeOS's alert central) once the database
	// is open.
	var monitorNotify atomic.Pointer[func(title, body string)]
	hostname, _ := os.Hostname()
	monitorInstance := fmt.Sprintf("%s:%d (openpoet %s)", hostname, cfg.Port, BuildVersion)
	alertPublisher := &monitoring.OutboxPublisher{Instance: monitorInstance}
	monitorRun := monitoring.Start(monitoring.Options{
		DBPath:    cfg.DBPath,
		Instance:  monitorInstance,
		Publisher: alertPublisher,
		Logf:      log.Printf,
		Notify: func(title, body string) {
			if f := monitorNotify.Load(); f != nil {
				(*f)(title, body)
			}
		},
	})
	log.SetOutput(io.MultiWriter(os.Stderr, &monitoring.LogTap{Monitor: monitoring.Default}))

	// Initialize database (with silent recovery on migration failure)
	db, err := initDatabase(cfg.DBPath)
	if err != nil {
		if errors.Is(err, errProtectedDatabase) {
			log.Fatal(errProtectedDatabase)
		}
		// Unrecoverable: serve error page and wait for user action
		log.Printf("[DB] Unrecoverable error: %v", err)
		for {
			serveMigrationError(cfg)
			log.Printf("[DB] User requested retry...")
			db, err = initDatabase(cfg.DBPath)
			if err == nil {
				break
			}
			if errors.Is(err, errProtectedDatabase) {
				log.Fatal(errProtectedDatabase)
			}
			log.Printf("[DB] Retry failed: %v", err)
		}
	}
	defer db.Close()
	alertPublisher.SetDB(db)

	// Collect active sessions for auto-restore after server is fully initialized
	ctx := context.Background()
	if interrupted, err := db.MarkInterruptedAutomationCommands(ctx); err != nil {
		log.Printf("Warning: could not close interrupted automation commands: %v", err)
	} else if interrupted > 0 {
		log.Printf("[Automation] %d command(s) interrupted by the restart marked indeterminate", interrupted)
	}
	sessionsToRestore, _ := db.ListActiveSessions(ctx)
	reportService, reportServiceErr := application.NewReportService(db)
	if reportServiceErr != nil {
		log.Printf("Warning: structured reports unavailable: %v", reportServiceErr)
	}

	// Clean up stale streaming AI messages (server restart means in-flight streams are lost)
	if err := db.FixStaleStreamingMessages(ctx); err != nil {
		log.Printf("Warning: failed to fix stale streaming messages: %v", err)
	}
	runCodexTranscriptCleanup(ctx, db)

	// Initialize encryptor: OPENPOET_ENCRYPT_KEY, else the key file next to the
	// database, else a key created there (legacy key for existing encrypted
	// data, random for a fresh install). See internal/security/keyfile.go.
	encryptor, keySource, err := security.LoadEncryptor(security.KeyOptions{
		EnvKey:        cfg.EncryptKey,
		KeyFile:       security.KeyFilePath(cfg.DBPath),
		FindEncrypted: func() (string, string, bool, error) { return db.FindEncryptedValue(ctx) },
		Logf:          log.Printf,
	})
	if err != nil {
		log.Fatalf("Failed to initialize encryptor: %v", err)
	}
	log.Printf("[Security] Encryption key source: %s", keySource)

	// Initialize WebSocket hub
	hub := websocket.NewHub()
	go hub.Run()

	// Initialize session manager
	sessionMgr := session.NewManager(db, hub, cfg.Address())

	// Initialize config syncer
	configSync := configsync.NewConfigSyncer(db, encryptor.Decrypt, cfg.Address())

	// Built-in skill: the design guide agents follow when publishing HTML
	// artifacts. Registered once; never overwrites or resurrects a skill.
	if err := configsync.EnsureHTMLArtifactSkill(context.Background(), db); err != nil {
		log.Printf("Warning: Failed to register the html-artifact skill: %v", err)
	}

	// Docs become artifacts: every Doc that has no artifact yet is copied into
	// one. The Docs table is never changed. The copy runs beside the server,
	// which does not wait for it (it takes seconds on a large table); a Doc
	// opens as a Doc until its copy exists. It runs on every start and copies
	// only what is missing, so a failure is retried by the next start.
	go func() {
		report, err := db.MigrateLegacyDocsToArtifacts(context.Background(), application.MaskArtifactText)
		if err != nil {
			log.Printf("[Docs] Copying Docs into artifacts failed: %v", err)
			return
		}
		if report.Copied > 0 || report.Remasked > 0 || report.Pending > 0 || report.MismatchCount > 0 || len(report.Failed) > 0 {
			log.Printf("[Docs] Docs copied into artifacts: %d this start, %d of %d in all, %d not copied, %d differing from their Doc, %d failed; %d hold masked text, %d masked this start",
				report.Copied, report.Mapped, report.Eligible, report.Pending, report.MismatchCount, len(report.Failed), report.Masked, report.Remasked)
		}
	}()

	// Initialize web push service
	webpush, err := notifications.NewWebPushService(db, cfg.VAPIDEmail)
	if err != nil {
		log.Printf("Warning: Failed to initialize web push service: %v", err)
	}

	// Initialize notification service
	notifService := notifications.NewService(db, hub, webpush)
	notifyAlert := func(title, body string) {
		if err := notifService.Send(context.Background(), "", "error", title, body, ""); err != nil {
			log.Printf("[monitoring] in-app notification failed: %v", err)
		}
	}
	monitorNotify.Store(&notifyAlert)
	monitoring.SetSessionScope(func(sessionID string) (monitoring.SessionScope, bool) {
		return sessionMgr.MonitorScope(context.Background(), sessionID)
	})

	// Initialize hook handler (before API so it can be passed as dependency)
	hookHandler := handlers.NewHookHandler(hub, notifService, sessionMgr)

	// Initialize API handlers
	api := handlers.NewAPI(db, hub, sessionMgr, configSync, encryptor, notifService, hookHandler)
	openAIProviderBridge := providerbridge.NewManager(
		providerbridge.NewEncryptedAIConfigStore(db, encryptor),
		os.Getenv("OPENPOET_CLAUDE_CODE_PROXY_BIN"),
	)
	api.SetProviderBridge(openAIProviderBridge)

	// Devbox port publishing (off unless OPENPOET_DEVBOX_PUBLISH=1). A bad
	// configuration disables the feature and is logged; it never stops startup.
	devboxCfg, devboxCfgErr := devboxpublish.ConfigFromEnv()
	if devboxCfgErr != nil {
		log.Printf("[devbox-publish] disabled: %v", devboxCfgErr)
		devboxCfg.Enabled = false
	}
	devboxPublisher := devboxpublish.NewService(devboxCfg, db, devboxpublish.NewExecHost(devboxCfg),
		devboxpublish.NewDNS(devboxCfg), devboxpublish.NewResolver(devboxCfg))
	api.SetDevboxPublisher(devboxPublisher)
	if devboxCfg.Enabled {
		log.Printf("[devbox-publish] enabled for %d container(s), host ports %d-%d, URL %s, DNS %s, resolver %q",
			len(devboxCfg.Prefixes), devboxCfg.PortMin, devboxCfg.PortMax, devboxCfg.URL("{app}"), devboxCfg.DNSMode, devboxCfg.Resolver)
		go devboxPublisher.RunGarbageCollector(context.Background(), 10*time.Minute)
	}

	// Initialize binary auto-updater
	appUpdater := updater.New(BuildVersion)
	api.SetUpdater(appUpdater)

	// Initialize structured view handler (JSONL event browser)
	svHandler := handlers.NewStructuredViewHandler(db, hub, api.DecryptFunc())
	svHandler.SetEffectiveModelRecorder(sessionMgr.RecordEffectiveModel)
	api.SetStructuredView(svHandler)
	sessionMgr.OnProviderSessionIDChange = svHandler.HandleSessionSourceChange
	hookHandler.OnReconcileEffectiveModel = func(sessionID string) {
		svHandler.ReconcileEffectiveModel(context.Background(), sessionID)
	}

	// Initialize other handlers
	fileHandler := handlers.NewFileHandler(api)
	gitHandler := handlers.NewGitHandler(api)
	voiceHandler := handlers.NewVoiceHandler(api, func() (voice.ProviderType, string, string) {
		// Get provider type from settings, default to openai
		providerSetting, _ := db.GetSetting(context.Background(), "whisper_provider")
		if providerSetting == "" {
			providerSetting = "openai"
		}
		provider := voice.ProviderType(providerSetting)

		// Get model from settings (empty = use default for provider)
		model, _ := db.GetSetting(context.Background(), "whisper_model")

		// Get API key based on provider (decrypt from DB)
		var key string
		switch provider {
		case voice.ProviderOpenAI:
			key = decryptSetting(db, encryptor, "openai_api_key")
			if key == "" {
				key = cfg.OpenAIKey
			}
		case voice.ProviderGroq:
			key = decryptSetting(db, encryptor, "groq_api_key")
			if key == "" {
				key = cfg.GroqKey
			}
		}

		return provider, key, model
	})
	wsHandler := handlers.NewWebSocketHandler(hub, api, webpush)

	// Wire hub into config syncer for live progress
	configSync.SetHub(hub)

	// Initialize AI provider manager (per-slot providers)
	apiURL := fmt.Sprintf("http://localhost:%d", cfg.Port)
	providerMgr := initProviderManager(db, encryptor, apiURL)
	aiHandler := handlers.NewAIHandler(api, providerMgr)
	if reportService != nil {
		aiHandler.SetReportService(reportService)
	}

	// Wire AI handler into API for AI chat functionality
	api.SetAIHandler(aiHandler)

	// Wire tool executor and custom tools provider into SDK providers (lazy binding — provider created before handler)
	providerMgr.SetToolExecutor(aiHandler)
	providerMgr.SetCustomToolsProvider(aiHandler)

	// Wire AI provider reinitialization callbacks
	api.ReinitAIProviders = func() {
		newMgr := initProviderManager(db, encryptor, apiURL)
		newMgr.SetToolExecutor(aiHandler)
		newMgr.SetCustomToolsProvider(aiHandler)
		aiHandler.SetProviderManager(newMgr)
		providerMgr = newMgr
		log.Printf("[AI] All providers reinitialized after config change")
	}
	// Legacy callback — also reinit providers when flat settings change
	api.ReinitAIProvider = api.ReinitAIProviders

	// Initialize tunnel remote access
	jwtSecret := loadOrGenerateJWTSecret(db)
	pairingMgr := tunnel.NewPairingManager(db, encryptor, []byte(jwtSecret))
	api.SetPairingManager(pairingMgr)

	// Wire build-time relay URL into handlers
	handlers.DefaultRelayURL = DefaultRelayURL

	api.SetTunnelDeps(&handlers.TunnelDeps{
		DB:         db,
		Encryptor:  encryptor,
		Hub:        hub,
		Port:       cfg.Port,
		PairingMgr: pairingMgr,
	})

	// Compose the typed platform services only after every process-owned
	// dependency exists. Failure is intentionally isolated to Automation's
	// platform surface; the legacy UI and routes remain available.
	if err := api.ConfigurePlatformServices(handlers.PlatformServices{
		DB:             db,
		Hub:            hub,
		SessionManager: sessionMgr,
		ConfigSync:     configSync,
		Encryptor:      encryptor,
		HookHandler:    hookHandler,
		FileHandler:    fileHandler,
		GitHandler:     gitHandler,
		VoiceHandler:   voiceHandler,
		StructuredView: svHandler,
		Updater:        appUpdater,
		AIHandler:      aiHandler,
		Notifications:  notifService,
		WebPush:        webpush,
		ReinitializeAI: api.ReinitAIProviders,
	}); err != nil {
		log.Printf("[Automation] Platform capabilities unavailable: %v", err)
	} else {
		readiness := api.PlatformAutomationReadiness()
		log.Printf("[Automation] Platform capabilities ready: total=%d mutations=%d reads=%d", readiness.Total, readiness.Mutations, readiness.Reads)
	}
	// DeciQueue app connections (contract v1): one loop per connection.
	api.StartDeciQueue(context.Background())
	// Artifact questions: one card per artifact; legacy cards (one per
	// question) still open are merged.
	api.StartArtifactCardMerge(context.Background())

	// Initialize OTEL handler for Claude Code token tracking
	otelHandler := handlers.NewOTELHandler(db)

	// Conflict radar (Phase 1, observe-only): taps the hook firehose, keeps an
	// in-memory claim index, and emits conflict.detected / session.awaiting_input
	// / session.turn_completed to the durable outbox. It never denies anything.
	coord := coordinator.New(db)
	coord.OnEscalate = func(inc coordinator.Incident) {
		ctx := context.Background()
		sessionID := ""
		if len(inc.Sessions) > 0 {
			sessionID = inc.Sessions[0]
		}
		body := fmt.Sprintf("Incident %s: %s (%s) — %s", inc.ID, inc.Rule, inc.Severity, inc.ScopeKey)
		if err := notifService.Send(ctx, sessionID, "warning", "Conflict between sessions detected", body, ""); err != nil {
			log.Printf("[Coordinator] escalation notification failed: %v", err)
		}
		if _, err := aiHandler.CreateProactiveNotification(ctx, "warning", "conflict", "Conflict between sessions detected", body, nil, map[string]interface{}{
			"incident_id": inc.ID,
			"rule":        inc.Rule,
			"severity":    inc.Severity,
			"sessions":    inc.Sessions,
		}); err != nil {
			log.Printf("[Coordinator] proactive escalation failed: %v", err)
		}
	}
	// Phase 4: the pluggable brain. Fired once per critical incident; it
	// re-validates the LLM's proposed action against the project dial, daily
	// budget, and hallucination checks before executing as the coordinator
	// client. The ai_coordinator slot (nil when unconfigured = no spend).
	brainEscalator := func(ctx context.Context, incidentID, title, body string, extra map[string]interface{}) {
		if _, err := aiHandler.CreateProactiveNotification(ctx, "warning", "conflict", title, body, nil, extra); err != nil {
			log.Printf("[Brain] escalation failed: %v", err)
		}
	}
	brainConsultant := brain.NewConsultant(
		db,
		api.PlatformCapabilityRegistry(),
		// Resolve the ai_coordinator provider AND its model — but only if the
		// slot is actually ASSIGNED. An unassigned slot must return nil (no
		// spend): GetProvider(nil) would otherwise auto-detect a real provider
		// and spend on every critical incident, violating no-spend-at-rest.
		func(ctx context.Context) (llm.Provider, string) {
			cfg, err := db.GetAIConfigForSlot(ctx, string(llm.SlotCoordinator))
			if err != nil || cfg == nil {
				return nil, ""
			}
			return providerMgr.GetProvider(llm.SlotCoordinator), cfg.Model
		},
		func(ctx context.Context) string {
			if agent, err := db.GetAIAgentByName(ctx, "Coordinator"); err == nil && agent != nil {
				return agent.SystemPrompt
			}
			return "You are OpenPoet's fleet coordinator. Respond with one JSON action."
		},
		brainEscalator,
	)
	coord.OnBrainConsult = brainConsultant.Consult

	coord.LastInput = hookHandler.LastSessionInput
	coord.Start()
	hookHandler.OnToolEvent = coord.OnHookEvent
	// A turn that ends asking the person something without a card becomes
	// one (decisions_turn_questions: observe by default).
	hookHandler.OnTurnBoundary = api.ObserveTurnBoundary
	hookHandler.OnAttention = coord.RecordAttention
	sessionMgr.OnSessionAttention = coord.RecordAttention
	// Phase 3: the radar's first synchronous hand — deny a write permission
	// when the file is contested by another live session, and drop the denied
	// session's claim so it cannot mutually lock out the real holder.
	hookHandler.ConsultConflict = coord.ConsultWrite
	hookHandler.ReleaseClaim = coord.ReleaseClaim

	// Phase 5: the synchronous PreToolUse gate (L2). Strictly opt-in per project
	// (conflict_policy in {gate, enforce}) and globally kill-switchable — every
	// non-opted path and every error fails OPEN so the gate can never brick a
	// session. This is the only control point that reaches
	// dangerously_skip_permissions sessions (they never fire PermissionRequest).
	hookHandler.GatePreToolUse = func(ctx context.Context, sessionID, toolName string, toolInput map[string]interface{}) (bool, string) {
		// Global kill switch: absent/anything-but-"false" = enabled.
		if v, _ := db.GetSetting(ctx, "conflict_enforcement_enabled"); strings.EqualFold(strings.TrimSpace(v), "false") {
			return false, ""
		}
		s, err := db.GetSession(ctx, sessionID)
		if err != nil || s == nil {
			return false, ""
		}
		p, err := db.GetProject(ctx, s.ProjectID)
		if err != nil || p == nil {
			return false, ""
		}
		switch p.ConflictPolicy {
		case "gate", "enforce":
			return coord.Gate(sessionID, toolName, toolInput)
		default:
			return false, "" // observe/warn never block — opt-in is real
		}
	}

	// Provision the built-in coordinator automation client (grant-gated: no
	// approvals scopes) and drop its one-time token next to the DB.
	coordinatorTokenPath := filepath.Join(filepath.Dir(cfg.DBPath), "coordinator.token")
	if err := automation.EnsureCoordinatorClient(context.Background(), db, coordinatorTokenPath); err != nil {
		log.Printf("[Coordinator] ensure coordinator client: %v", err)
	}

	// Phase 7.4: TOFU host-key ledger for every SSH surface.
	sshauth.SetKnownHostStore(db)

	// Phase 7.4: a remote transport drop is reconnected through the same
	// auto-restore path a daemon restart uses, retrying with backoff for
	// ~24 minutes (see handlers.RemoteReconnector) instead of killing the
	// session on a network blip. Boot restores of remote sessions that fail
	// to start their runner are retried the same way.
	remoteReconnector := api.EnableRemoteReconnect()
	sessionMgr.OnRemoteSessionDropped = remoteReconnector.Dropped

	// Wire AI evaluation callbacks into session manager
	sessionMgr.OnSessionStart = func(sessionID string) {
		log.Printf("[AI-Session] >>> OnSessionStart callback fired for session %s", sessionID[:8])
		// Record task history if session is linked to a task
		if task, err := db.GetTaskForSession(context.Background(), sessionID); err == nil && task != nil {
			api.RecordTaskHistory(context.Background(), task.ID, task.ProjectID, "session_started", map[string]interface{}{
				"session_id": sessionID,
			}, "system", sessionID)
		}
		aiHandler.EvaluateSession(context.Background(), sessionID, "session_start", nil)
	}
	sessionMgr.OnSessionFlush = func(sessionID string) {
		log.Printf("[OTEL] >>> OnSessionFlush callback fired for session %s", sessionID[:8])
		otelHandler.FlushSession(sessionID)
		// Drop the session's live claims from the conflict radar. This MUST
		// live on the flush callback (fired on every terminal path, including
		// user-stop) — OnSessionEnd skips user-stopped sessions, and a ghost
		// live claim would fire false critical conflicts against later peers.
		coord.ForgetSession(sessionID)
		// Free any workspace lane this session held (every terminal path).
		if err := db.ReleaseWorkspaceLeaseBySession(context.Background(), sessionID); err != nil {
			log.Printf("[Workspace] lease release failed for session %s: %v", sessionID, err)
		}
		// Expire all notifications for this session and clean up hook state
		go notifService.MarkSessionRead(context.Background(), sessionID)
		hookHandler.ClearSession(sessionID)
		if reportService != nil {
			if _, err := reportService.CaptureSessionLifecycle(context.Background(), sessionID); err != nil {
				log.Printf("[Reports] Failed to persist lifecycle report for session %s: %v", sessionID, err)
			}
		}
	}
	sessionMgr.OnSessionEnd = func(sessionID string, output []byte) {
		log.Printf("[AI-Session] >>> OnSessionEnd callback fired for session %s (outputLen=%d)", sessionID[:8], len(output))
		// Stop structured view watcher for this session
		svHandler.StopSessionWatcher(sessionID)
		// Record basic session_ended history (AI may enrich with summary later)
		if task, err := db.GetTaskForSession(context.Background(), sessionID); err == nil && task != nil {
			api.RecordTaskHistory(context.Background(), task.ID, task.ProjectID, "session_ended", map[string]interface{}{
				"session_id": sessionID,
			}, "system", sessionID)
		}
		aiHandler.EvaluateSession(context.Background(), sessionID, "session_end", output)
	}

	// Wire AI evaluation callback into hook handler for mid-session triggers
	hookHandler.OnEvaluateSession = func(sessionID string, trigger string, outputSnapshot []byte) bool {
		return aiHandler.EvaluateSession(context.Background(), sessionID, trigger, outputSnapshot)
	}
	sessionMgr.OnUserPromptSubmitted = func(sessionID string) {
		hookHandler.ScheduleSessionEvaluation(sessionID)
	}

	// Wire task/suggestion guard callbacks for debounced evaluation
	hookHandler.HasLinkedTask = func(sessionID string) bool {
		task, err := db.GetTaskForSession(context.Background(), sessionID)
		return err == nil && task != nil
	}
	hookHandler.HasRecentSuggestions = func(sessionID string) bool {
		since := time.Now().Add(-3 * time.Minute)
		has, err := db.HasRecentAISuggestions(context.Background(), sessionID, since)
		return err == nil && has
	}

	// Wire activity tracking callback into hook handler
	hookHandler.OnActivityTouch = func(sessionID string) {
		db.TouchSessionActivity(context.Background(), sessionID)
	}

	// Wire plan persistence callback into hook handler
	hookHandler.OnPlanUpdated = func(sessionID string, planContent string) {
		ctx := context.Background()

		// Read old plan before overwriting (for history tracking)
		oldPlan, _, _ := db.GetSessionPlan(ctx, sessionID)
		oldPlanLen := len(oldPlan)

		if err := db.UpdateSessionPlan(ctx, sessionID, planContent); err != nil {
			log.Printf("[hooks] Failed to save plan for session %s: %v", sessionID, err)
			return
		}
		log.Printf("[hooks] Plan saved for session %s (%d bytes)", sessionID[:8], len(planContent))
		hub.BroadcastHookEvent(sessionID, &websocket.Message{
			Type: websocket.MsgTypeSessionPlanUpdated,
			Data: map[string]interface{}{"session_id": sessionID},
		})

		// Record plan_updated event in task history if session is linked to a task
		if task, err := db.GetTaskForSession(ctx, sessionID); err == nil && task != nil {
			api.RecordTaskHistory(ctx, task.ID, task.ProjectID, "plan_updated", map[string]interface{}{
				"plan_length":     len(planContent),
				"old_plan_length": oldPlanLen,
				"is_rewrite":      oldPlanLen > 0,
			}, "system", sessionID)
		}
	}

	// Wire OTEL handler into API for live session metrics
	api.SetOTELHandler(otelHandler)

	// Initialize MCP HTTP handler (always enabled — auth middleware protects it).
	// The --mcp-http flag and mcp_http_enabled setting are kept for backward compatibility.
	mcpHandler := mcp.NewHTTPHandler(
		fmt.Sprintf("http://localhost:%d", cfg.Port),
		func() string { return loadMCPAPIKey(context.Background(), db, encryptor) },
		func() mcp.ToolPolicy {
			policyStr, _ := db.GetSetting(context.Background(), "mcp_tool_policy_http")
			return mcp.ParsePolicy(policyStr)
		},
		db,
	)
	_ = *mcpHTTP // kept for backward compatibility

	// Set up router
	r := chi.NewRouter()

	// Middleware
	r.Use(middleware.Logger)
	r.Use(middleware.Recoverer)
	// Inside Recoverer: sees a handler panic first (and re-raises it).
	r.Use((&monitoring.HTTPWatch{Monitor: monitoring.Default}).Middleware)
	r.Use(middleware.Compress(5))
	r.Use(automation.CapturePeerAddress)

	// DEBUG: Log static file requests with Content-Type and User-Agent
	if *debugFlag {
		r.Use(func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				path := r.URL.RequestURI()
				if strings.HasPrefix(path, "/static/") || path == "/sw.js" || path == "/" || path == "/manifest.json" {
					ua := r.Header.Get("User-Agent")
					log.Printf("[DEBUG-REQ] %s %s UA=%s", r.Method, path, ua)

					// Wrap response writer to capture Content-Type
					dw := &debugResponseWriter{ResponseWriter: w, path: path}
					next.ServeHTTP(dw, r)

					ct := w.Header().Get("Content-Type")
					log.Printf("[DEBUG-RES] %s Content-Type=%s Status=%d Size=%d", path, ct, dw.statusCode, dw.bytesWritten)
					return
				}
				next.ServeHTTP(w, r)
			})
		})
	}

	// Same-origin only: no CORS headers are sent, the Host header must name this
	// machine (DNS-rebinding defence) and requests carrying a foreign Origin are
	// refused. Must run before tunnel.AuthMiddleware, which strips the tunnel header.
	r.Use(handlers.HostOriginGuard(allowedHosts(cfg.Bind), api.PublicHost))

	// Tunnel auth middleware (only activates for tunnel-originated requests)
	r.Use(tunnel.AuthMiddleware(db, []byte(jwtSecret)))

	// Per-install UI credential: planted on page/asset loads, required (along
	// with the opst1_/opav1_ bearers and paired-device cookie) to authorize a
	// REST mutation. This closes the "unauthenticated localhost /api" hole.
	uiCookieSecret := loadOrGenerateUICookieSecret(db)
	r.Use(handlers.EnsureUICookieMiddleware(uiCookieSecret))
	r.Use(handlers.ResolveActorMiddleware(db, []byte(jwtSecret), uiCookieSecret))

	if config.AccessDev(cfg.Bind, cfg.Port) {
		lab, labErr := access.NewLab(ctx)
		if labErr != nil {
			log.Printf("[access] disposable lab unavailable")
		} else {
			defer lab.Close()
			r.Handle("/api/access/*", http.StripPrefix("/api/access", handlers.AccessLab(lab)))
		}
	}

	// MCP HTTP endpoint (always registered, auth-protected)
	r.Handle("/mcp", mcpHandler)

	// Server-to-server automation API. Authentication is mandatory even for
	// localhost and the handler rejects browser origins and non-loopback peers.
	automationDeps := automation.Dependencies{
		Capabilities:         api.CapabilityRegistry(),
		PlatformCapabilities: api.PlatformCapabilityRegistry(),
		Snapshot:             db,
		Waiter:               db,
		Sessions:             db,
		ProjectScope:         db,          // resolves client project_filter tag membership
		SessionIDs:           db,          // resolves session target id prefixes
		Links:                api.Links(), // web "url" of task results, from the public base URL
	}
	if reportService != nil {
		automationDeps.Reports = reportService
	}
	r.Mount("/api/automation/v1", automation.NewHandler(db, automationDeps))

	// DeciQueue app (contract v1): one-time artifact links (/o/{ticket}),
	// outside /api; the ticket is the only credential.
	api.RegisterDeciQueueRoutes(r)

	// API routes
	// DEBUG: Client error reporting endpoint
	if *debugFlag {
		r.Post("/api/debug/client-error", func(w http.ResponseWriter, r *http.Request) {
			var body struct {
				Error string `json:"error"`
				UA    string `json:"ua"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				http.Error(w, "bad request", 400)
				return
			}
			log.Printf("[CLIENT-ERROR] UA=%s\n%s", body.UA, body.Error)
			w.WriteHeader(200)
			w.Write([]byte(`{"ok":true}`))
		})

		r.Post("/api/debug/client-log", func(w http.ResponseWriter, r *http.Request) {
			var body struct {
				Tag  string `json:"tag"`
				Msg  string `json:"msg"`
				Logs []struct {
					Tag string `json:"tag"`
					Msg string `json:"msg"`
					Ts  string `json:"ts"`
				} `json:"logs"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				http.Error(w, "bad request", 400)
				return
			}
			if len(body.Logs) > 0 {
				for _, entry := range body.Logs {
					if entry.Ts != "" {
						log.Printf("[FRONTEND][%s] %s [%s]", entry.Tag, entry.Msg, entry.Ts)
					} else {
						log.Printf("[FRONTEND][%s] %s", entry.Tag, entry.Msg)
					}
				}
			} else if body.Tag != "" {
				log.Printf("[FRONTEND][%s] %s", body.Tag, body.Msg)
			}
			w.WriteHeader(200)
		})
	}

	// Always-on client log endpoint (outside debug block) for input-flow diagnostics
	r.Post("/api/client-log", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Tag  string `json:"tag"`
			Msg  string `json:"msg"`
			Logs []struct {
				Tag string `json:"tag"`
				Msg string `json:"msg"`
				Ts  string `json:"ts"`
			} `json:"logs"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, "bad request", 400)
			return
		}
		if len(body.Logs) > 0 {
			for _, entry := range body.Logs {
				if entry.Ts != "" {
					log.Printf("[FRONTEND][%s] %s [%s]", entry.Tag, entry.Msg, entry.Ts)
				} else {
					log.Printf("[FRONTEND][%s] %s", entry.Tag, entry.Msg)
				}
			}
		} else if body.Tag != "" {
			log.Printf("[FRONTEND][%s] %s", body.Tag, body.Msg)
		}
		w.WriteHeader(200)
	})

	r.Route("/api", func(r chi.Router) {
		// Version
		r.Get("/version", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Cache-Control", "no-store")
			json.NewEncoder(w).Encode(map[string]string{"version": BuildVersion})
		})
		// Error monitoring: incidents, and a test alert on the event feed.
		r.Get("/monitoring/incidents", monitoring.IncidentsHandler)
		r.Post("/monitoring/test", monitoring.TestHandler)

		// Harness model catalogs (for model pickers)
		r.Get("/models", api.ListHarnessModels)

		// Projects
		r.Get("/projects", api.ListProjects)
		r.Post("/projects", api.CreateProject)
		r.Post("/projects/scaffold", api.ScaffoldProject)
		r.Get("/projects/scaffold/root", api.GetProjectsRoot)
		r.Get("/projects/{id}", api.GetProject)
		r.Put("/projects/{id}", api.UpdateProject)
		r.Delete("/projects/{id}", api.DeleteProject)
		r.Post("/projects/{id}/duplicate", api.DuplicateProject)
		r.Post("/projects/{id}/validate", api.ValidateProject)
		r.Post("/projects/{id}/sync-config", api.SyncProjectConfig)
		r.Get("/projects/{id}/compose", api.GetProjectCompose)
		r.Get("/projects/{id}/compose/logs", api.GetProjectComposeLogs)
		r.Post("/projects/{id}/compose/approve", api.ApproveProjectCompose)
		r.Post("/projects/{id}/compose/up", api.ProjectComposeUp)
		r.Post("/projects/{id}/compose/down", api.ProjectComposeDown)
		r.Post("/projects/{id}/compose/restart", api.ProjectComposeRestart)
		r.Get("/projects/{id}/memory-doc", api.GetMemoryDoc)
		r.Put("/projects/{id}/memory-doc", api.UpdateMemoryDoc)
		// Memory Doc approval (AI-proposed edits)
		r.Post("/memory-doc/propose", api.ProposeMemoryDoc)
		r.Post("/memory-doc/approve/{docId}", api.ApproveMemoryDoc)
		r.Post("/memory-doc/reject/{docId}", api.RejectMemoryDoc)
		// Task proposal approval (single task create/update)
		r.Post("/task-proposal/approve/{docId}", api.ApproveTaskProposal)
		r.Post("/task-proposal/reject/{docId}", api.RejectTaskProposal)
		// Skill proposal approval (create/update project skill)
		r.Post("/skill-proposal/approve/{docId}", api.ApproveSkillProposal)
		r.Post("/skill-proposal/reject/{docId}", api.RejectSkillProposal)
		// Tool execution proposal approval
		r.Post("/tool-proposal/approve/{docId}", api.ApproveToolProposal)
		r.Post("/tool-proposal/reject/{docId}", api.RejectToolProposal)
		// Project Tasks
		r.Get("/projects/{id}/tasks", api.ListProjectTasks)
		r.Post("/projects/{id}/tasks", api.CreateProjectTask)
		r.Put("/projects/{id}/tasks/reorder", api.ReorderProjectTasks)
		r.Get("/projects/{id}/tasks/session-summary", api.GetTaskSessionSummary)
		r.Get("/projects/{id}/tasks/{taskId}", api.GetProjectTask)
		r.Put("/projects/{id}/tasks/{taskId}", api.UpdateProjectTask)
		r.Patch("/projects/{id}/tasks/{taskId}/status", api.UpdateTaskStatus)
		r.Delete("/projects/{id}/tasks/{taskId}", api.DeleteProjectTask)
		r.Post("/projects/{id}/tasks/{taskId}/duplicate", api.DuplicateProjectTask)
		r.Get("/projects/{id}/tasks/{taskId}/sessions", api.ListTaskSessions)
		r.Get("/projects/{id}/tasks/{taskId}/history", api.ListTaskHistory)
		r.Post("/projects/{id}/tasks/{taskId}/history", api.AddTaskComment)
		r.Post("/projects/{id}/tasks/{taskId}/approve", api.ApproveTaskVerification)
		r.Post("/projects/{id}/tasks/{taskId}/reject", api.RejectTaskVerification)
		r.Get("/projects/{id}/tasks/{taskId}/documents", api.ListTaskDocuments)

		// Global Tasks (cross-project)
		r.Post("/tasks/approve-bulk", api.ApproveTaskVerificationBulk)
		r.Get("/tasks/session-summary", api.GetAllTaskSessionSummary)
		r.Get("/tasks", api.ListAllTasks)
		r.Put("/tasks/reorder", api.ReorderAllTasks)

		// Directory browser (for project creation/editing)
		r.Get("/browse", api.BrowseDirectory)
		r.Post("/browse/remote", api.BrowseRemoteDirectory)

		r.Get("/projects/{id}/files", fileHandler.ListProjectFiles)
		r.Get("/projects/{id}/files/view/*", fileHandler.ViewProjectFile)
		r.Post("/projects/{id}/files/write", fileHandler.WriteProjectFile)
		r.Get("/projects/{id}/files/preview/*", fileHandler.PreviewProjectFile)
		r.Get("/projects/{id}/files/raw/*", fileHandler.DownloadProjectFile)
		r.Post("/projects/{id}/files/raw", fileHandler.UploadProjectFile)

		// Git
		r.Get("/projects/{id}/git/branches", gitHandler.GetBranches)
		r.Get("/projects/{id}/git/status", gitHandler.GetStatus)
		r.Post("/projects/{id}/git/stage", gitHandler.StageFiles)
		r.Post("/projects/{id}/git/unstage", gitHandler.UnstageFiles)
		r.Post("/projects/{id}/git/commit", gitHandler.Commit)
		r.Get("/projects/{id}/git/log", gitHandler.GetLog)
		r.Get("/projects/{id}/git/diff", gitHandler.GetDiff)
		r.Get("/projects/{id}/git/show", gitHandler.GetShow)

		// Sessions
		r.Get("/sessions", api.ListSessions)
		r.Get("/sessions/active-details", api.GetActiveSessionDetails)
		r.Post("/sessions", api.CreateSession)
		r.Get("/sessions/{id}", api.GetSession)
		r.Get("/sessions/{id}/output", api.GetSessionOutput)
		r.Get("/sessions/{id}/history", api.GetSessionHistory)
		r.Get("/sessions/{id}/messages", api.GetSessionMessages)
		r.Get("/sessions/{id}/events", api.GetSessionEvents)
		r.Post("/sessions/{id}/events/watch", api.StartWatchingSessionEvents)
		r.Delete("/sessions/{id}/events/watch", api.StopWatchingSessionEvents)
		r.Get("/sessions/{id}/plan", api.GetSessionPlan)
		r.Get("/sessions/{id}/documents", api.ListSessionDocuments)
		r.Delete("/sessions/{id}", api.DeleteSession)
		r.Post("/sessions/{id}/reopen", api.ReopenSession)

		// Session input
		r.Post("/sessions/{id}/input", api.SendSessionInput)
		r.Post("/sessions/{id}/model", api.SetSessionModel)
		r.Post("/sessions/{id}/effort", api.SetSessionEffort)
		r.Post("/sessions/{id}/permission-mode", api.SetSessionPermissionMode)
		r.Get("/sessions/{id}/tools", api.GetResolvedSessionTools)

		// Session-Task integration
		r.Get("/sessions/{id}/task", api.GetSessionLinkedTask)
		r.Post("/sessions/{id}/link-task", api.LinkSessionTask)
		r.Post("/sessions/{id}/unlink-task", api.UnlinkSessionTask)
		r.Post("/sessions/{id}/evaluate", api.TriggerSessionEvaluation)
		r.Post("/sessions/{id}/suggest-task-data", aiHandler.HandleSuggestTaskData)

		// Session files
		r.Get("/sessions/{id}/files", fileHandler.ListFiles)
		r.Get("/sessions/{id}/files/view/*", fileHandler.ViewFile)
		r.Get("/sessions/{id}/files/preview/*", fileHandler.PreviewFile)
		r.Get("/sessions/{id}/files/*", fileHandler.DownloadFile)
		r.Post("/sessions/{id}/files", fileHandler.UploadFiles)
		r.Post("/sessions/{id}/files/paste", fileHandler.PasteImage)
		r.Post("/sessions/{id}/image-prompt-hint", hookHandler.HandleImagePromptHint)

		// Config - Skills
		r.Get("/config/skills", api.ListSkills)
		r.Post("/config/skills", api.CreateSkill)
		r.Get("/config/skills/export", api.ExportSkills)
		r.Post("/config/skills/import", api.ImportSkills)
		r.Get("/config/skills/{id}", api.GetSkill)
		r.Put("/config/skills/{id}", api.UpdateSkill)
		r.Delete("/config/skills/{id}", api.DeleteSkill)
		r.Post("/config/skills/{id}/duplicate", api.DuplicateSkill)
		r.Get("/config/skills/{id}/versions", api.ListSkillVersions)
		r.Post("/config/skills/{id}/versions/{versionId}/restore", api.RestoreSkillVersion)

		// Config - MCP Servers
		r.Get("/config/mcps", api.ListMCPServers)
		r.Post("/config/mcps", api.CreateMCPServer)
		r.Get("/config/mcps/{id}", api.GetMCPServer)
		r.Put("/config/mcps/{id}", api.UpdateMCPServer)
		r.Delete("/config/mcps/{id}", api.DeleteMCPServer)

		// Config - AI Configs
		r.Get("/config/ai-configs", api.ListAIConfigs)
		r.Post("/config/ai-configs", api.CreateAIConfig)
		r.Put("/config/ai-configs/{id}", api.UpdateAIConfig)
		r.Delete("/config/ai-configs/{id}", api.DeleteAIConfig)
		r.Get("/config/ai-configs/{id}/openai-oauth", api.GetOpenAIOAuthStatus)
		r.Post("/config/ai-configs/{id}/openai-oauth/start", api.StartOpenAIOAuth)
		r.Delete("/config/ai-configs/{id}/openai-oauth", api.DisconnectOpenAIOAuth)
		r.Get("/config/openai-oauth-logins/{loginID}", api.GetOpenAIOAuthLogin)
		r.Post("/config/openai-oauth-logins/{loginID}/cancel", api.CancelOpenAIOAuthLogin)
		r.Get("/config/ai-config-assignments", api.GetAIConfigAssignments)
		r.Put("/config/ai-config-assignments", api.UpdateAIConfigAssignments)

		// Config - Agents
		r.Get("/config/agents", api.ListAgents)
		r.Post("/config/agents", api.CreateAgent)
		r.Get("/config/agents/{id}", api.GetAgent)
		r.Put("/config/agents/{id}", api.UpdateAgent)
		r.Delete("/config/agents/{id}", api.DeleteAgent)

		// Config - Settings
		r.Get("/config/settings", api.GetSettings)
		r.Put("/config/settings", api.UpdateSettings)
		r.Post("/config/sync-all", api.SyncAllConfig)

		// Config - MCP Tools list (all available tool names per context)
		r.Get("/config/mcp-tools", func(w http.ResponseWriter, r *http.Request) {
			ctx := r.URL.Query().Get("context")
			type toolInfo struct {
				Name        string `json:"name"`
				Description string `json:"description"`
			}
			var result []toolInfo
			if ctx == "chat" {
				for _, t := range llm.ChatTools() {
					result = append(result, toolInfo{Name: t.Name, Description: t.Description})
				}
			} else {
				for _, t := range mcp.AllTools() {
					result = append(result, toolInfo{Name: t.Name, Description: t.Description})
				}
			}
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(result)
		})

		// Config - MCP API Key
		r.Post("/config/mcp-api-key/generate", api.GenerateMCPAPIKey)
		r.Get("/config/mcp-api-key/status", api.GetMCPAPIKeyStatus)
		r.Delete("/config/mcp-api-key", api.RevokeMCPAPIKey)

		// MCP stdio servers (mcp-serve) subscribe here to learn when a share or
		// tool policy changes, so open sessions get tools/list_changed.
		r.Get("/mcp/tool-changes", mcp.ToolChangesStream)

		// Config - Tool Policies
		r.Get("/config/tool-policies", api.GetToolPolicies)
		r.Put("/config/tool-policies", api.UpdateToolPolicies)

		// Project Tool Policy
		r.Get("/projects/{id}/tool-policy", api.GetProjectToolPolicy)
		r.Put("/projects/{id}/tool-policy", api.UpdateProjectToolPolicy)
		r.Get("/projects/{id}/tools", api.GetResolvedProjectTools)

		// Project Shares
		r.Get("/projects/{id}/shares", api.GetProjectShares)
		r.Put("/projects/{id}/shares", api.UpdateProjectShares)

		// Tags (global CRUD)
		r.Get("/tags", api.ListAllTags)
		r.Post("/tags", api.CreateTag)
		r.Put("/tags/{id}", api.UpdateTag)
		r.Delete("/tags/{id}", api.DeleteTagHandler)

		// Project tag assignments
		r.Get("/projects/{id}/tags", api.GetProjectTags)
		r.Put("/projects/{id}/tags", api.UpdateProjectTags)

		// Project Skills
		r.Get("/projects/{id}/skills", api.GetProjectSkills)
		r.Put("/projects/{id}/skill-config", api.SaveProjectSkillConfig)
		r.Post("/projects/{id}/skills", api.CreateProjectSkillHandler)
		r.Put("/projects/{id}/skills/{skillId}", api.UpdateProjectSkillHandler)
		r.Delete("/projects/{id}/skills/{skillId}", api.DeleteProjectSkillHandler)

		// Project MCP Servers
		r.Get("/projects/{id}/mcp-servers", api.GetProjectMCPServers)
		r.Get("/projects/{id}/mcp-servers/{mcpId}", api.GetProjectMCPServerHandler)
		r.Post("/projects/{id}/mcp-servers", api.CreateProjectMCPServerHandler)
		r.Put("/projects/{id}/mcp-servers/{mcpId}", api.UpdateProjectMCPServerHandler)
		r.Delete("/projects/{id}/mcp-servers/{mcpId}", api.DeleteProjectMCPServerHandler)
		r.Get("/projects/{id}/browser-profiles", api.ListBrowserProfilesHandler)
		r.Post("/projects/{id}/browser-profiles", api.CreateBrowserProfileHandler)
		r.Put("/projects/{id}/browser-profiles/default", api.SetDefaultBrowserProfileHandler)
		r.Put("/projects/{id}/browser-profiles/{profileId}", api.UpdateBrowserProfileHandler)
		r.Delete("/projects/{id}/browser-profiles/{profileId}", api.DeleteBrowserProfileHandler)

		// Project custom tools
		r.Get("/projects/{id}/custom-tools", api.ListProjectTools)
		r.Post("/projects/{id}/custom-tools", api.CreateProjectTool)
		r.Put("/projects/{id}/custom-tools/{toolId}", api.UpdateProjectTool)
		r.Delete("/projects/{id}/custom-tools/{toolId}", api.DeleteProjectTool)

		// Voice
		r.Post("/voice/transcribe", voiceHandler.Transcribe)
		r.Post("/voice/uploads/{uploadId}/chunks/{index}", voiceHandler.UploadChunk)
		r.Post("/voice/uploads/{uploadId}/complete", voiceHandler.CompleteUpload)
		r.Delete("/voice/uploads/{uploadId}", voiceHandler.DiscardUpload)

		// Notifications
		r.Get("/notifications", api.GetNotifications)
		r.Get("/notifications/active", api.GetActiveNotifications)
		r.Get("/notifications/unread-count", api.GetNotificationUnreadCount)
		r.Put("/notifications/{id}/read", api.MarkNotificationRead)
		r.Put("/notifications/read-all", api.MarkAllNotificationsRead)
		r.Post("/notifications/subscribe", wsHandler.HandlePushSubscribe)
		r.Delete("/notifications/subscribe", wsHandler.HandlePushUnsubscribe)
		r.Get("/notifications/vapid", wsHandler.HandleVAPIDPublicKey)
		r.Post("/notifications/test-push", wsHandler.HandleTestPush)
		r.Get("/notifications/preference", wsHandler.HandleNotificationPreference)
		r.Put("/notifications/preference", wsHandler.HandleSetNotificationPreference)

		// Hooks
		r.Post("/hooks/permission", hookHandler.HandlePermission)
		r.Post("/hooks/permission/{sessionId}/respond", hookHandler.HandlePermissionRespond)
		r.Post("/hooks/event", hookHandler.HandleEvent)
		r.Post("/hooks/pretooluse", hookHandler.HandlePreToolUseGate) // Phase 5 synchronous gate
		r.Get("/hooks/pending/{sessionId}", hookHandler.HandleGetPending)
		r.Post("/hooks/task-notification/{sessionId}/respond", hookHandler.HandleTaskNotificationRespond)

		// Temp Documents
		r.Post("/documents", api.CreateTempDocument)
		r.Get("/documents/{id}", api.GetTempDocument)

		// HTML Artifacts (versioned, stored in the database)
		r.Get("/links", api.GetLink)
		// Devbox ports (a session publishes a port of its own container)
		r.Get("/devbox/ports", api.ListDevboxPorts)
		r.Post("/devbox/ports", api.PublishDevboxPort)
		r.Delete("/devbox/ports/{app}", api.UnpublishDevboxPort)
		// Decision queue (cards the human answers one at a time)
		r.Get("/decisions", api.ListDecisions)
		r.Post("/decisions", api.CreateDecision)
		r.Get("/decisions/desk", api.DecisionDesk)
		r.Post("/decisions/next", api.NextDecision)
		r.Get("/decisions/{ref}", api.GetDecision)
		r.Patch("/decisions/{ref}", api.UpdateDecision)
		r.Post("/decisions/{ref}/cancel", api.CancelDecision)
		r.Post("/decisions/{ref}/decline", api.DeclineDecision)
		r.Post("/decisions/{ref}/open", api.OpenDecision)
		r.Post("/decisions/{ref}/snooze", api.SnoozeDecision)
		r.Post("/decisions/{ref}/answer", api.AnswerDecision)
		r.Post("/decisions/{ref}/complement", api.ComplementDecision)
		r.Post("/decisions/{ref}/request-context", api.RequestDecisionContext)
		r.Post("/decisions/{ref}/skip", api.SkipDecision)
		r.Post("/decisions/{ref}/mark", api.MarkDecision)
		r.Get("/deciqueue/connections", api.ListDeciQueueConnections)
		r.Post("/deciqueue/connections", api.ConnectDeciQueue)
		r.Delete("/deciqueue/connections/{id}", api.DisconnectDeciQueue)
		r.Get("/decisions/agent-names", api.ListDecisionAgentNames)
		r.Put("/decisions/agent-names", api.SetDecisionAgentName)
		r.Post("/artifacts", api.CreateArtifact)
		r.Get("/artifacts", api.ListArtifacts)
		r.Get("/artifacts/legacy-docs/report", api.LegacyDocsReport)
		r.Get("/artifacts/{id}", api.GetArtifact)
		r.Put("/artifacts/{id}", api.UpdateArtifact)
		r.Patch("/artifacts/{id}", api.PatchArtifact)
		r.Post("/artifacts/{id}/patch", api.PatchArtifactContent)
		r.Get("/artifacts/{id}/versions/{version}", api.GetArtifactVersion)
		r.Post("/artifacts/{id}/versions/{version}/export", api.ExportArtifactVersion)
		r.Get("/artifacts/{id}/render", api.RenderArtifact)
		r.Get("/artifacts/{id}/annotations", api.ListArtifactAnnotations)
		r.Post("/artifacts/{id}/annotations", api.CreateArtifactAnnotation)
		r.Post("/artifacts/{id}/annotations/{annotationId}/resolve", api.ResolveArtifactAnnotation)
		r.Post("/artifacts/{id}/annotations/{annotationId}/reopen", api.ReopenArtifactAnnotation)
		r.Post("/artifacts/{id}/send-to-agent", api.SendArtifactAnnotationsToAgent)
		r.Get("/artifacts/{id}/questions", api.ListArtifactQuestions)
		r.Put("/artifacts/{id}/answers", api.SaveArtifactAnswers)
		r.Delete("/artifacts/{id}/answers/{questionId}", api.WithdrawArtifactAnswer)

		// AI
		r.Get("/ai/status", aiHandler.HandleStatus)
		r.Post("/ai/test-connection", aiHandler.HandleTestConnection)
		r.Post("/ai/chat", aiHandler.HandleChat)
		r.Get("/ai/conversations", aiHandler.HandleListConversations)
		r.Delete("/ai/conversations", aiHandler.HandleDeleteAllConversations)
		r.Get("/ai/conversations/{id}", aiHandler.HandleGetConversation)
		r.Delete("/ai/conversations/{id}", aiHandler.HandleDeleteConversation)
		r.Post("/ai/conversations/{id}/stop", aiHandler.HandleStopChat)
		r.Get("/ai/active-stream", aiHandler.HandleActiveStream)
		r.Get("/ai/conversations/{id}/stream", aiHandler.HandleStreamReconnect)
		r.Post("/ai/initiate-memory-doc-edit", aiHandler.HandleInitiateMemoryDocEdit)
		r.Post("/ai/initiate-task-creation", aiHandler.HandleInitiateTaskCreation)
		r.Post("/ai/initiate-task-discussion", aiHandler.HandleInitiateTaskDiscussion)
		r.Post("/ai/initiate-skill-customization", aiHandler.HandleInitiateSkillCustomization)
		r.Post("/ai/generate-skill", aiHandler.HandleGenerateSkill)
		r.Post("/ai/validate-skill", aiHandler.HandleValidateSkill)
		r.Get("/ai/tool-definitions", aiHandler.HandleToolDefinitions)

		// AI Suggestions
		r.Get("/ai/suggestions", aiHandler.ListSuggestions)
		r.Post("/ai/suggestions/{id}/accept", aiHandler.AcceptSuggestion)
		r.Post("/ai/suggestions/{id}/dismiss", aiHandler.DismissSuggestion)
		r.Post("/ai/suggestions/{id}/discuss", aiHandler.HandleDiscussSuggestion)

		// AI Proactive
		r.Post("/ai/conversations/{id}/read", aiHandler.HandleMarkRead)
		r.Get("/ai/unread-count", aiHandler.HandleUnreadCount)
		r.Post("/ai/test-proactive", aiHandler.HandleTestProactive)

		// Token usage
		r.Get("/token-usage/summary", api.GetTokenUsageSummary)
		r.Delete("/token-usage", api.ClearTokenUsage)

		// Binary Auto-Update
		r.Get("/update/check", api.CheckUpdate)
		r.Post("/update/apply", api.ApplyUpdate)

		// Remote Access / Tunnel
		r.Get("/tunnel/status", api.GetTunnelStatus)
		r.Post("/tunnel/enable", api.EnableTunnel)
		r.Post("/tunnel/disable", api.DisableTunnel)
		r.Get("/tunnel/devices", api.ListPairedDevices)
		r.Delete("/tunnel/devices/{id}", api.RevokePairedDevice)
		r.Delete("/tunnel/devices/{id}/permanent", api.DeletePairedDevice)
		r.Post("/tunnel/pair-confirm", api.ConfirmPairing)
	})

	// Test-only endpoints (only available when OPENPOET_TEST_MODE=1)
	if os.Getenv("OPENPOET_TEST_MODE") == "1" {
		log.Printf("[TEST] Test mode enabled — test endpoints available")
		r.Post("/api/test/seed-token-usage", api.SeedTokenUsage)
		r.Post("/api/test/sessions", testCreateSession(db))
		r.Post("/api/test/sessions/{sessionID}/pty", testInjectSessionPTY(sessionMgr))
		r.Post("/api/test/tunnel-jwt", testMintTunnelJWT(db, jwtSecret))
	}

	// OTLP endpoints (standard paths for OpenTelemetry HTTP/JSON)
	r.Post("/v1/metrics", otelHandler.HandleMetrics)
	r.Post("/v1/traces", otelHandler.HandleTraces)
	r.Post("/v1/logs", otelHandler.HandleLogs)

	// WebSocket routes
	r.Get("/ws/session/{id}", wsHandler.HandleSessionWS)
	r.Get("/ws/events", wsHandler.HandleEventsWS)

	// Tunnel pairing routes (outside /api, exempt from auth)
	r.Get("/pair", pairingMgr.HandlePairingPage)
	r.Get("/pair/status", pairingMgr.HandlePairingStatus)

	// Static files and SPA - use web.FS from embed
	webFS := web.FS

	// Serve static files with proper cache headers
	staticFS, _ := fs.Sub(webFS, "static")
	staticHandler := http.StripPrefix("/static/", http.FileServer(http.FS(staticFS)))
	r.Handle("/static/*", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.RawQuery != "" {
			// Versioned assets (?v=hash) — content-addressed, cache indefinitely
			w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
		} else {
			// Non-versioned (vendor libs, images) — short cache with revalidation
			w.Header().Set("Cache-Control", "public, max-age=3600, must-revalidate")
		}
		staticHandler.ServeHTTP(w, r)
	}))

	// Serve service worker with version injection
	r.Get("/sw.js", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/javascript")
		w.Header().Set("Cache-Control", "no-store")
		data, _ := fs.ReadFile(webFS, "sw.js")
		content := strings.ReplaceAll(string(data), "__BUILD_VERSION__", BuildVersion)
		w.Write([]byte(content))
	})

	r.Get("/manifest.json", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		data, _ := fs.ReadFile(webFS, "manifest.json")
		w.Write(data)
	})

	// Serve index.html with version injection for all SPA routes
	serveApp := func(w http.ResponseWriter, r *http.Request) {
		if fileHandler.ServePreviewReferrerAsset(w, r) {
			return
		}
		w.Header().Set("Content-Type", "text/html")
		w.Header().Set("Cache-Control", "no-store")
		data, err := fs.ReadFile(webFS, "templates/index.html")
		if err != nil {
			http.Error(w, "Not Found", http.StatusNotFound)
			return
		}
		content := strings.ReplaceAll(string(data), "__BUILD_VERSION__", BuildVersion)
		w.Write([]byte(content))
	}
	// A document link whose id stands for an artifact goes to the artifact;
	// any other /app/doc/<id> is opened by the app, like every SPA route.
	r.Get("/app/doc/{id}", api.RedirectDocumentLink(serveApp))
	r.Get("/*", serveApp)

	// Start task due date checker goroutine
	go runTaskDueChecker(db, notifService, hub)

	// Start binary update checker goroutine
	go runUpdateChecker(db, appUpdater, hub)

	codexCleanupCtx, stopCodexCleanup := context.WithCancel(context.Background())
	go runCodexTranscriptCleanupLoop(codexCleanupCtx, db)

	// Event-outbox janitor: evict stale consumer cursors and prune retained
	// events. Runs once at boot then hourly. Evicting dead consumers is what
	// keeps a single abandoned cursor from pinning the prune floor at zero.
	outboxJanitorCtx, stopOutboxJanitor := context.WithCancel(context.Background())
	runOutboxJanitor(outboxJanitorCtx, db)
	go runOutboxJanitorLoop(outboxJanitorCtx, db)

	// Create server
	// WriteTimeout is 600s to support long-polling hook permission requests (up to 590s).
	// The GET /mcp SSE stream overrides it per write (see mcp.handleGetStream).
	// ReadTimeout is 180s so large uploads (e.g. ~1MB voice recordings via the
	// relay tunnel on slow uplinks) don't get cut mid-stream.
	server := &http.Server{
		Addr:         cfg.Address(),
		Handler:      r,
		ReadTimeout:  180 * time.Second,
		WriteTimeout: 600 * time.Second,
		IdleTimeout:  120 * time.Second,
	}

	// Check for port conflicts before binding.
	// macOS allows 0.0.0.0 and 127.0.0.1 to coexist on the same port,
	// which silently shadows traffic. Probe the port to detect this.
	probeAddr := fmt.Sprintf("127.0.0.1:%d", cfg.Port)
	if conn, err := net.DialTimeout("tcp", probeAddr, 200*time.Millisecond); err == nil {
		conn.Close()
		log.Fatalf("Port %d is already in use by another process", cfg.Port)
	}

	// Bind listener on the main goroutine so port conflicts fail immediately
	ln, err := net.Listen("tcp", cfg.Address())
	if err != nil {
		log.Fatalf("Failed to listen on %s: %v", cfg.Address(), err)
	}
	log.Printf("OpenPoet starting on http://%s", cfg.Address())

	// Serve in background
	go func() {
		if err := server.Serve(ln); err != nil && err != http.ErrServerClosed {
			log.Fatalf("Server error: %v", err)
		}
	}()

	// Auto-connect tunnel if previously enabled (non-blocking)
	go func() {
		time.Sleep(2 * time.Second) // let server start first
		if enabled, _ := db.GetSetting(context.Background(), "tunnel_enabled"); enabled == "true" {
			log.Printf("[TUNNEL] Auto-connecting (previously enabled)")
			api.AutoConnectTunnel()
		}
	}()

	deployWatchCtx, stopDeployWatch := context.WithCancel(context.Background())
	defer stopDeployWatch()

	// Auto-restore previously active sessions, then sweep orphaned workspace
	// leases (crash strands, failed restores). The sweep runs even with zero
	// sessions to restore — that is exactly the case after a crash whose
	// sessions all ended before the DB was preserved.
	go func() {
		time.Sleep(2 * time.Second) // let server start first
		restoreCtx := context.Background()
		// Restores, then resumes the sessions whose turn the restart cut and
		// reports the deploy that caused it (platform.deploy.*).
		api.RestoreSessionsAfterRestart(restoreCtx, sessionsToRestore)
		go api.WatchDeploys(deployWatchCtx)
		if freed, err := db.ReleaseOrphanWorkspaceLeases(restoreCtx); err != nil {
			log.Printf("[Workspace] orphan lease sweep failed: %v", err)
		} else if freed > 0 {
			log.Printf("[Workspace] freed %d orphaned workspace lease(s)", freed)
		}
	}()

	// Wait for interrupt signal
	quit := make(chan os.Signal, 1)
	signal.Notify(quit, syscall.SIGINT, syscall.SIGTERM)
	<-quit

	log.Println("Shutting down...")
	stopCodexCleanup()
	stopOutboxJanitor()
	coord.Stop()

	// Disconnect tunnel
	api.DisconnectTunnel()

	// Close AI provider sessions (SDK providers may have persistent subprocesses)
	providerMgr.CloseAll()

	// Stop structured view watchers
	svHandler.StopAllWatchers()

	// Record which sessions are mid-turn before stopping them: the agents'
	// SessionEnd hooks during the stop must not read as finished turns.
	stopDeployWatch()
	api.SnapshotSessionsForRestart()

	// Stop all sessions (preserve DB state for auto-restore on next startup)
	sessionMgr.StopAllForRestart()

	// Provider proxies are stopped after their Claude Code sessions so refreshed
	// OAuth credentials can be encrypted one final time before shutdown.
	openAIProviderBridge.Close()

	// Stop WebSocket hub
	hub.Stop()

	// Graceful shutdown
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	if err := server.Shutdown(ctx); err != nil {
		log.Printf("Server shutdown error: %v", err)
	}

	// Last: a clean stop removes the running marker, so the next start does
	// not report a crash.
	monitorRun.Stop()

	fmt.Println("OpenPoet stopped")
}

// loadMCPAPIKey supports legacy plaintext rows while keeping encrypted rows
// fail-closed: a missing IV or decryption failure can never turn ciphertext
// into an accepted credential.
func loadMCPAPIKey(ctx context.Context, db *database.DB, encryptor *security.Encryptor) string {
	if db == nil {
		return ""
	}
	key, err := db.GetSetting(ctx, "mcp_api_key")
	if err != nil || key == "" {
		return ""
	}
	iv, err := db.GetSetting(ctx, "mcp_api_key_iv")
	if err != nil || iv == "" {
		if strings.HasPrefix(key, "dm_") {
			return key
		}
		return ""
	}
	if encryptor == nil {
		return ""
	}
	plaintext, err := encryptor.Decrypt(key, iv)
	if err != nil {
		return ""
	}
	return plaintext
}

var errProtectedDatabase = errors.New("access state may be present, database recovery requires offline reconciliation")

// Refuse replacement on inspection failure as well as on any access table.
// A partial migration can already have created access policy state.
func canRecoverLegacy(path string) bool {
	abs, err := filepath.Abs(path)
	if err != nil {
		return false
	}
	uri := url.URL{Scheme: "file", Path: filepath.ToSlash(abs), RawQuery: "mode=ro"}
	db, err := sql.Open("sqlite", uri.String())
	if err != nil {
		return false
	}
	defer db.Close()
	var count int
	return db.QueryRow("SELECT count(*) FROM sqlite_master WHERE type='table' AND lower(name) GLOB 'access_*'").Scan(&count) == nil && count == 0
}

// initDatabase tries to open/migrate the database. On failure, it silently
// attempts recovery: backs up the old DB, creates a fresh one, and copies data over.
func initDatabase(dbPath string) (*database.DB, error) {
	db, err := database.New(dbPath)
	if err == nil {
		return db, nil
	}

	if !canRecoverLegacy(dbPath) {
		return nil, errProtectedDatabase
	}
	log.Printf("[DB] Migration failed: %v — attempting silent recovery...", err)

	// Silent recovery: backup old DB, create fresh, recover data
	backupPath := dbPath + ".bak." + time.Now().Format("20060102-150405")
	if renameErr := os.Rename(dbPath, backupPath); renameErr != nil {
		log.Printf("[DB] Recovery: could not backup DB: %v", renameErr)
		// Try removing instead
		if rmErr := os.Remove(dbPath); rmErr != nil {
			return nil, fmt.Errorf("migration failed and recovery impossible: %w", err)
		}
		backupPath = ""
	}

	// Create fresh DB
	db, freshErr := database.New(dbPath)
	if freshErr != nil {
		// Restore backup if possible
		if backupPath != "" {
			os.Rename(backupPath, dbPath)
		}
		return nil, fmt.Errorf("migration failed and fresh install also failed: %w", freshErr)
	}

	// Recover data from backup
	if backupPath != "" {
		recoverDataFromBackup(db, backupPath)
	}

	log.Printf("[DB] Silent recovery successful")
	return db, nil
}

// serveMigrationError starts a minimal HTTP server showing a generic error page.
// Blocks until the user clicks "Tentar Novamente".
func serveMigrationError(cfg *config.Config) {
	ready := make(chan struct{}, 1)

	mux := http.NewServeMux()

	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Write([]byte(migrationErrorPageHTML))
	})

	mux.HandleFunc("/api/migration/retry", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "POST" {
			http.Error(w, "Method not allowed", 405)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"ok":true}`))
		select {
		case ready <- struct{}{}:
		default:
		}
	})

	server := &http.Server{
		Addr:    cfg.Address(),
		Handler: mux,
	}

	errLn, listenErr := net.Listen("tcp", cfg.Address())
	if listenErr != nil {
		log.Fatalf("[DB] Failed to listen on %s: %v", cfg.Address(), listenErr)
	}
	log.Printf("[DB] Serving error page on http://%s", cfg.Address())
	go func() {
		if err := server.Serve(errLn); err != nil && err != http.ErrServerClosed {
			log.Printf("[DB] Error server failed: %v", err)
		}
	}()

	<-ready

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	server.Shutdown(shutdownCtx)
}

// loadOrGenerateJWTSecret loads the tunnel JWT secret from DB or generates a new one.
func loadOrGenerateJWTSecret(db *database.DB) string {
	jwtSecret, _ := db.GetSetting(context.Background(), "tunnel_jwt_secret")
	if jwtSecret == "" {
		generatedKey, err := security.GenerateKey()
		if err != nil {
			log.Printf("[TUNNEL] Failed to generate JWT secret: %v", err)
			return ""
		}
		jwtSecret = generatedKey
		db.SetSetting(context.Background(), "tunnel_jwt_secret", jwtSecret)
	}
	return jwtSecret
}

// loadOrGenerateUICookieSecret loads the per-install UI cookie secret from DB
// or generates a new one. Presenting this secret as the openpoet_ui cookie is
// what authorizes a browser (same-origin) to perform REST mutations.
func loadOrGenerateUICookieSecret(db *database.DB) string {
	ctx := context.Background()
	secret, _ := db.GetSetting(ctx, "ui_cookie_secret")
	// Secrets minted before the settings endpoint stopped returning them were
	// readable by any local caller; replace them once. Browsers pick up the
	// new cookie on their next page load.
	if rotated, _ := db.GetSetting(ctx, "ui_cookie_secret_rotated"); rotated != "1" {
		secret = ""
		db.SetSetting(ctx, "ui_cookie_secret_rotated", "1")
	}
	if secret == "" {
		generatedKey, err := security.GenerateKey()
		if err != nil {
			log.Printf("[UI] Failed to generate UI cookie secret: %v", err)
			return ""
		}
		secret = generatedKey
		db.SetSetting(ctx, "ui_cookie_secret", secret)
	}
	return secret
}

// allowedHosts returns the extra Host names HostOriginGuard accepts besides IP
// literals, localhost and the OS hostname: the bind address when it is a name,
// plus the comma-separated OPENPOET_ALLOWED_HOSTS ("*" disables the check).
func allowedHosts(bind string) []string {
	hosts := strings.Split(os.Getenv("OPENPOET_ALLOWED_HOSTS"), ",")
	if bind != "" {
		hosts = append(hosts, bind)
	}
	return hosts
}

// decryptSetting reads an encrypted setting, auto-migrating plaintext values.
func decryptSetting(db *database.DB, enc *security.Encryptor, key string) string {
	ctx := context.Background()
	value, err := db.GetSetting(ctx, key)
	if err != nil || value == "" {
		return ""
	}

	iv, ivErr := db.GetSetting(ctx, key+"_iv")
	if ivErr != nil || iv == "" {
		// Legacy plaintext — migrate it
		encrypted, newIV, encErr := enc.Encrypt(value)
		if encErr != nil {
			return value // degraded: return plaintext
		}
		_ = db.SetSetting(ctx, key, encrypted)
		_ = db.SetSetting(ctx, key+"_iv", newIV)
		n := 8
		if len(value) < 6 {
			_ = db.SetSetting(ctx, key+"_preview", "***")
		} else {
			if len(value) < n {
				n = len(value) / 2
			}
			_ = db.SetSetting(ctx, key+"_preview", value[:n]+"...")
		}
		return value
	}

	plaintext, err := enc.Decrypt(value, iv)
	if err != nil {
		log.Printf("[Settings] Failed to decrypt %s: %v", key, err)
		return ""
	}
	return plaintext
}

// initProviderManager creates a ProviderManager with per-slot configs from the database.
func initProviderManager(db *database.DB, enc *security.Encryptor, apiURL string) *llm.ProviderManager {
	pm := llm.NewProviderManager(apiURL)
	ctx := context.Background()

	for _, slot := range []llm.Slot{llm.SlotChat, llm.SlotBackground, llm.SlotSession, llm.SlotCoordinator} {
		cfg, err := db.GetAIConfigForSlot(ctx, string(slot))
		if err != nil || cfg == nil {
			log.Printf("[AI] Slot %s: no config assigned (auto-detect)", slot)
			continue
		}

		// Decrypt the API key
		apiKey := ""
		if cfg.APIKeyEncrypted != "" && cfg.APIKeyIV != "" {
			decrypted, decErr := enc.Decrypt(cfg.APIKeyEncrypted, cfg.APIKeyIV)
			if decErr != nil {
				log.Printf("[AI] Slot %s: failed to decrypt API key for config %q: %v", slot, cfg.Name, decErr)
			} else {
				apiKey = decrypted
			}
		}

		pm.SetSlotConfig(slot, &llm.ProviderConfig{
			ID:           cfg.ID,
			ProviderType: cfg.ProviderType,
			APIKey:       apiKey,
			Model:        cfg.Model,
			BaseURL:      cfg.BaseURL,
			ExtraJSON:    cfg.ExtraJSON,
		})
		log.Printf("[AI] Slot %s: config=%q type=%s model=%s", slot, cfg.Name, cfg.ProviderType, cfg.Model)
	}

	return pm
}

// recoverDataFromBackup copies data from an old DB backup into the fresh DB.
func recoverDataFromBackup(db *database.DB, backupPath string) {
	tables := []string{
		"projects", "sessions", "skills",
		"mcp_servers", "settings", "push_subscriptions", "notifications",
		"ai_conversations", "ai_messages", "memory_docs", "ai_configs", "ai_config_assignments",
		"temp_documents", "project_tasks",
	}

	_, err := db.Exec(fmt.Sprintf("ATTACH DATABASE '%s' AS old_db", backupPath))
	if err != nil {
		log.Printf("[DB] Recovery: could not attach backup: %v", err)
		return
	}
	defer db.Exec("DETACH DATABASE old_db")

	for _, table := range tables {
		result, err := db.Exec(fmt.Sprintf("INSERT OR IGNORE INTO main.%s SELECT * FROM old_db.%s", table, table))
		if err != nil {
			log.Printf("[DB] Recovery: table %s skipped (%v)", table, err)
			continue
		}
		if rows, _ := result.RowsAffected(); rows > 0 {
			log.Printf("[DB] Recovery: table %s — %d rows recovered", table, rows)
		}
	}
}

// runTaskDueChecker runs every 60s checking for overdue and upcoming tasks.
func runTaskDueChecker(db *database.DB, notifService *notifications.Service, hub *websocket.Hub) {
	ticker := time.NewTicker(60 * time.Second)
	defer ticker.Stop()

	for range ticker.C {
		ctx := context.Background()

		// Check overdue tasks
		overdue, err := db.ListOverdueTasks(ctx)
		if err != nil {
			continue
		}
		for _, task := range overdue {
			// Get project name for notification
			project, err := db.GetProject(ctx, task.ProjectID)
			projectName := fmt.Sprintf("project %d", task.ProjectID)
			if err == nil {
				projectName = project.Name
			}

			title := fmt.Sprintf("Task Overdue: %s", task.Title)
			body := fmt.Sprintf("Task in %s is past due", projectName)
			notifService.Send(ctx, "", "warning", title, body, fmt.Sprintf("/app/project/%d", task.ProjectID))
			db.MarkTaskDueNotified(ctx, task.ID)
		}

		// Check upcoming tasks (due within 30 minutes)
		upcoming, err := db.ListUpcomingTasks(ctx, 30*time.Minute)
		if err != nil {
			continue
		}
		for _, task := range upcoming {
			project, err := db.GetProject(ctx, task.ProjectID)
			projectName := fmt.Sprintf("project %d", task.ProjectID)
			if err == nil {
				projectName = project.Name
			}

			title := fmt.Sprintf("Task Due Soon: %s", task.Title)
			body := fmt.Sprintf("Task in %s is due within 30 minutes", projectName)
			notifService.Send(ctx, "", "info", title, body, fmt.Sprintf("/app/project/%d", task.ProjectID))
			db.MarkTaskDueNotified(ctx, task.ID)
		}
	}
}

// runUpdateChecker periodically checks for binary updates via GitHub Releases.
// Always runs — not configurable. Notifies once per release version.
func runUpdateChecker(db *database.DB, u *updater.Updater, hub *websocket.Hub) {
	// Initial delay to let server start and avoid contention at boot
	time.Sleep(30 * time.Second)

	checkOnce := func() {
		if updater.IsDevBuild(u.CurrentVersion) {
			return
		}

		ctx := context.Background()
		status, err := u.CheckForUpdate(ctx)
		if err != nil {
			log.Printf("[Updater] Check failed: %v", err)
			return
		}

		db.SetSetting(ctx, "auto_update_last_check", time.Now().Format(time.RFC3339))

		if status.Available {
			// Only notify once per release version
			notifiedVersion, _ := db.GetSetting(ctx, "auto_update_notified_version")
			if notifiedVersion == status.LatestVersion {
				return // already notified for this version
			}

			db.SetSetting(ctx, "auto_update_notified_version", status.LatestVersion)
			hub.BroadcastStateUpdate("update", map[string]interface{}{
				"action":  "available",
				"version": status.LatestVersion,
			})
			log.Printf("[Updater] New version available: v%s", status.LatestVersion)
		}
	}

	checkOnce()

	ticker := time.NewTicker(updater.CheckInterval)
	defer ticker.Stop()
	for range ticker.C {
		checkOnce()
	}
}

func runCodexTranscriptCleanupLoop(ctx context.Context, db *database.DB) {
	ticker := time.NewTicker(24 * time.Hour)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			runCodexTranscriptCleanup(ctx, db)
		}
	}
}

func runCodexTranscriptCleanup(ctx context.Context, db *database.DB) {
	stats, err := db.CleanupCodexTranscriptEvents(
		ctx,
		database.DefaultCodexTranscriptRetentionDays,
		database.DefaultCodexTranscriptMaxEvents,
	)
	if err != nil {
		log.Printf("[Codex] transcript cleanup failed: %v", err)
		return
	}
	if stats.ExpiredDeleted > 0 || stats.OverflowDeleted > 0 {
		log.Printf("[Codex] transcript cleanup removed %d expired and %d overflow event(s)", stats.ExpiredDeleted, stats.OverflowDeleted)
	}
}

// outboxRetention is how long an outbox event is kept before the janitor may
// prune it. Pruning only removes events at or below the minimum LIVE consumer
// cursor: a consumer that keeps polling or acking stays live and its unseen
// events are protected. The one deliberate trade-off is a consumer that goes
// silent past the staleness window — it is evicted first, so events it never
// saw may then be pruned. That is the intended escape from a dead cursor
// pinning the floor forever; a returning consumer simply re-registers at zero.
const outboxRetention = 14 * 24 * time.Hour

func runOutboxJanitorLoop(ctx context.Context, db *database.DB) {
	ticker := time.NewTicker(1 * time.Hour)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			runOutboxJanitor(ctx, db)
		}
	}
}

func runOutboxJanitor(ctx context.Context, db *database.DB) {
	// Evict dead consumer cursors first so they stop pinning the prune floor.
	evicted, err := db.EvictStaleEventOutboxConsumers(ctx, time.Now().Add(-database.DefaultEventOutboxConsumerStaleAfter))
	if err != nil {
		log.Printf("[Outbox] stale consumer eviction failed: %v", err)
	} else if evicted > 0 {
		log.Printf("[Outbox] evicted %d stale consumer cursor(s)", evicted)
	}
	pruned, err := db.PruneEventOutbox(ctx, time.Now().Add(-outboxRetention), 10000)
	if err != nil {
		log.Printf("[Outbox] prune failed: %v", err)
	} else if pruned > 0 {
		log.Printf("[Outbox] pruned %d retained event(s)", pruned)
	}
}

const migrationErrorPageHTML = `<!DOCTYPE html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>OpenPoet</title>
<style>
  * { box-sizing: border-box; margin: 0; padding: 0; }
  body {
    font-family: -apple-system, BlinkMacSystemFont, 'Segoe UI', Roboto, sans-serif;
    background: #1a1a2e; color: #e0e0e0;
    display: flex; justify-content: center; align-items: center;
    min-height: 100vh; padding: 20px;
  }
  .container {
    max-width: 420px; width: 100%%;
    background: #16213e; border-radius: 12px;
    padding: 32px; box-shadow: 0 4px 24px rgba(0,0,0,0.4);
    text-align: center;
  }
  .icon { font-size: 48px; margin-bottom: 16px; }
  h1 { font-size: 20px; margin-bottom: 12px; color: #e0e0e0; }
  p { color: #a0a0a0; font-size: 14px; margin-bottom: 24px; line-height: 1.5; }
  button {
    width: 100%%; padding: 14px; border: none; border-radius: 8px;
    font-size: 16px; font-weight: 600; cursor: pointer;
    background: #4361ee; color: white; transition: opacity 0.2s;
  }
  button:hover { opacity: 0.9; }
  button:disabled { opacity: 0.5; cursor: not-allowed; }
  .status { margin-top: 16px; font-size: 14px; display: none; }
  .spinner { display: inline-block; width: 16px; height: 16px;
    border: 2px solid #666; border-top-color: #fff; border-radius: 50%%;
    animation: spin 0.8s linear infinite; vertical-align: middle; margin-right: 8px;
  }
  @keyframes spin { to { transform: rotate(360deg); } }
</style>
</head>
<body>
<div class="container">
  <div class="icon">&#9888;&#65039;</div>
  <h1>The application could not start</h1>
  <p>An internal problem occurred. Check the logs for more details.</p>
  <button onclick="doRetry(this)">Try Again</button>
  <div class="status" id="status"><span class="spinner"></span> Reiniciando...</div>
</div>
<script>
function doRetry(btn) {
  btn.disabled = true;
  document.getElementById('status').style.display = 'block';
  fetch('/api/migration/retry', { method: 'POST' })
    .then(function() { setTimeout(function() { window.location.reload(); }, 3000); })
    .catch(function() { btn.disabled = false; document.getElementById('status').style.display = 'none'; });
}
</script>
</body>
</html>`
