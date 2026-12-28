package handlers

import (
	"context"
	"errors"
	"fmt"
	"log"
	"time"

	"openpoet/internal/application"
	"openpoet/internal/automation"
	"openpoet/internal/configsync"
	"openpoet/internal/database"
	"openpoet/internal/deployrecord"
	"openpoet/internal/notifications"
	"openpoet/internal/security"
	runtime "openpoet/internal/session"
	"openpoet/internal/sessioninput"
	"openpoet/internal/updater"
	"openpoet/internal/websocket"
	"openpoet/internal/workspace"
)

const (
	// Phase 5 added groups.list (config read), blackboard.get (exec read),
	// blackboard.put (exec write): +3 capabilities, +1 mutation, +2 reads.
	// Phase 6 added environments.approve_manifest (unsafe) + workspaces.discard
	// (destructive): +2 capabilities, +2 mutations, +0 reads.
	// Project scaffolding added projects.scaffold_root (config read) +
	// projects.scaffold (unsafe mutation): +2 capabilities, +1 mutation, +1 read.
	// Container lifecycle added compose.status/logs (reads) and
	// compose.approve/up/down/restart (mutations): +6 capabilities,
	// +4 mutations, +2 reads.
	// automation.commands.get (read) lets a client learn a command's outcome
	// after a timeout: +1 capability, +1 read.
	// sessions.set_permission_mode (mutation): +1 capability, +1 mutation.
	// workspaces.merge (mutation) and workspaces.plan_merges (read) retired
	// with workspace merge: -2 capabilities, -1 mutation, -1 read.
	// models.list (read) publishes each backend's models and the efforts
	// they accept: +1 capability, +1 read.
	// artifacts.questions.list (read) and artifacts.answers.save/withdraw
	// (mutations) let an artifact ask its reader questions: +3 capabilities,
	// +2 mutations, +1 read.
	// artifacts.patch (mutation) publishes a version from replacements
	// instead of the whole document: +1 capability, +1 mutation.
	// artifacts.annotations.send (mutation) tells the publishing session
	// about the open annotations and records the send on them: +1 capability,
	// +1 mutation.
	// sessions.turn_preflight (read) and sessions.reconcile_turn (mutation)
	// diagnose and close a turn the hooks left open: +2 capabilities, +1
	// mutation, +1 read.
	// The decision queue added decisions.get/list/desk (reads) and
	// decisions.create/update/cancel/next/open/snooze/answer/complement
	// (mutations): +11 capabilities, +8 mutations, +3 reads.
	// sessions.escalate_prompt (mutation): +1 capability, +1 mutation.
	// sessions.rename (mutation): +1 capability, +1 mutation.
	expectedPlatformCapabilities = 215
	expectedPlatformMutations    = 144
	expectedPlatformReads        = 71
)

// PlatformServices is the explicit runtime composition root for Automation.
// It deliberately accepts already-created process components so no adapter
// reaches back through HTTP or creates a second credential/provider owner.
type PlatformServices struct {
	DB             *database.DB
	Hub            *websocket.Hub
	SessionManager *runtime.Manager
	ConfigSync     *configsync.ConfigSyncer
	Encryptor      *security.Encryptor
	HookHandler    *HookHandler
	FileHandler    *FileHandler
	GitHandler     *GitHandler
	VoiceHandler   *VoiceHandler
	StructuredView *StructuredViewHandler
	Updater        *updater.Updater
	AIHandler      *AIHandler
	Notifications  *notifications.Service
	WebPush        *notifications.WebPushService
	ReinitializeAI func()
}

// PlatformApplicationServices is the immutable typed bundle shared by the
// Automation registry today and by legacy UI handlers as they migrate off
// their dual paths. It is published only after the complete inventory passes.
type PlatformApplicationServices struct {
	Configuration automation.ConfigurationPlatformServices
	Execution     automation.ExecutionPlatformServices
	Collaboration automation.CollaborationPlatformServices
	// BrowserProfiles is served to the UI only; it has no automation capability.
	BrowserProfiles *application.BrowserProfileService
}

type PlatformAutomationReadiness struct {
	Ready     bool `json:"ready"`
	Total     int  `json:"total"`
	Mutations int  `json:"mutations"`
	Reads     int  `json:"reads"`
}

func (a *API) ConfigurePlatformServices(services PlatformServices) error {
	if a == nil || a.capabilities == nil || a.taskService == nil {
		return errors.New("platform composition requires an initialized API")
	}
	a.clearPlatformComposition()
	if err := validatePlatformServices(services); err != nil {
		return err
	}

	effects := &platformEffects{api: a, db: services.DB, hub: services.Hub}
	reinitializer := platformAIReinitializer{callback: services.ReinitializeAI}
	projectService := application.NewProjectService(services.DB, services.Encryptor, effects, platformProjectPathValidator{})
	runtimeSettings := application.NewRuntimeSettingsValidator(modelCatalog, services.DB)
	projectService.SetRuntimeSettingsValidator(runtimeSettings)
	configurationService := application.NewConfigurationService(services.DB, services.Encryptor, effects, reinitializer, services.ConfigSync)
	configurationService.SetRuntimeSettingsValidator(runtimeSettings)
	configuration := automation.ConfigurationPlatformServices{
		Projects: projectService,
		ProjectOperations: application.NewProjectOperationService(
			services.DB, NewProjectOperationAdapter(a), effects,
		),
		Tags:            application.NewTagService(services.DB),
		Skills:          application.NewSkillService(services.DB, effects),
		Agents:          application.NewAIAgentService(services.DB, effects),
		AIConfigs:       application.NewAIConfigService(services.DB, services.Encryptor, effects, reinitializer),
		MCP:             application.NewMCPService(services.DB, services.Encryptor, effects),
		CustomTools:     application.NewCustomToolService(services.DB, services.Encryptor, effects),
		Configuration:   configurationService,
		ProjectScaffold: application.NewProjectScaffoldService(services.DB, projectService),
	}

	workspaceService := application.NewWorkspaceService(services.DB, NewGitCommandAdapter(services.GitHandler), services.ConfigSync)
	workspaceService.SetEnvironmentProvisioner(workspace.NewProvisioner(services.DB)) // Phase 6: environment.yaml provisioning
	workRunService := application.NewWorkRunService(services.DB)
	questions := platformSessionQuestions{hook: services.HookHandler, mgr: services.SessionManager}
	sessionService := application.NewSessionService(
		services.DB, services.SessionManager, services.ConfigSync, a.taskService,
		services.HookHandler, services.HookHandler, a.DecryptFunc(), effects,
		application.SessionCreationCollaborators{
			Environment:     platformSessionEnvironmentProvider{handler: services.AIHandler},
			Tasks:           platformSessionTaskNotifier{hook: services.HookHandler},
			Input:           platformSessionInputSubmitter{api: a},
			InitialInput:    platformSessionInitialPromptSubmitter{api: a, questions: questions},
			Settings:        platformSessionRuntimeSettings{api: a},
			Workspaces:      workspaceService,
			Signals:         services.HookHandler,
			WorkRuns:        workRunService,
			RuntimeSettings: runtimeSettings,
		},
	)
	sessionNames := application.NewSessionNameService(services.DB, a)
	services.StructuredView.SetTitleRecorder(sessionNames.ObserveTitle, sessionNames.AwaitsTitle)
	services.HookHandler.OnSessionRequest = func(sessionID, request string) {
		go func() {
			if err := sessionNames.ObserveRequest(context.Background(), sessionID, request); err != nil {
				log.Printf("[Sessions] naming session %s after its request failed: %v", sessionID, err)
			}
			if sessionNames.AwaitsTitle(context.Background(), sessionID) {
				services.StructuredView.WatchForTitle(sessionID)
			}
		}()
	}
	sessionQuestions := application.NewSessionQuestionService(services.DB, questions, effects)
	sessionQuestions.SetInputRecorder(services.HookHandler)
	sessionQuestions.SetEscalator(decisionPromptEscalator{api: a})
	sessionService.SetTurnReconciliation(platformSessionEventReader{handler: services.StructuredView}, sessionQuestions)
	execution := automation.ExecutionPlatformServices{
		Sessions:           sessionService,
		SessionQuestions:   sessionQuestions,
		SessionNames:       sessionNames,
		SessionWatchers:    application.NewSessionEventWatcherService(services.DB, NewSessionEventWatcherAdapter(services.StructuredView), effects),
		SessionSuggestions: application.NewSessionTaskSuggestionService(services.DB, services.SessionManager, platformSessionSuggestionProvider{handler: services.AIHandler}, effects),
		FileMutations:      application.NewFileMutationService(services.DB, services.FileHandler, effects),
		GitMutations:       application.NewGitMutationService(services.DB, NewGitMutationAdapter(services.GitHandler), effects),
		HookResponses:      application.NewHookResponseService(services.HookHandler, effects),
		Voice:              application.NewVoiceTranscriptionService(services.VoiceHandler),
		TunnelMutations:    application.NewTunnelMutationService(NewTunnelMutationAdapter(a), effects),
		UpdateMutations:    application.NewUpdateMutationService(services.Updater, a, effects),
		SessionQueries:     services.DB,
		SessionRuntime:     services.SessionManager,
		SessionEvents:      platformSessionEventReader{handler: services.StructuredView},
		SessionMessages:    application.NewSessionMessageService(services.DB, platformSessionEventReader{handler: services.StructuredView}),
		Files:              platformFileReader{handler: services.FileHandler},
		Git:                platformGitReader{handler: services.GitHandler},
		Tunnel:             platformTunnelReader{api: a},
		Updates:            services.Updater,
		Conflicts:          services.DB,
		Workspaces:         workspaceService,
		Blackboard:         services.DB,
		Environments:       application.NewEnvironmentService(services.DB),
		Compose:            application.NewComposeApplicationService(projectService, NewComposeRunnerAdapter(), services.DB),
		Commands:           services.DB,
		Links:              a.Links(),
	}

	// Documents are artifacts: what the document service creates is published
	// through the artifact service.
	artifactService := newPlatformArtifactService(a, services.DB, effects, sessionService)
	documentService := application.NewDocumentService(services.DB, platformMemoryMirror{api: a}, effects)
	documentService.SetArtifactPublisher(artifactService.Create)
	decisionEffectsReceiver := &decisionEffects{hub: services.Hub, sessions: sessionService, questions: sessionQuestions, artifacts: artifactService, declinedQuestions: a.declinedArtifactQuestions, notify: chainDecisionNotify(decisionUrgentNotify(services), a.deciqueueNotify)}
	decisions := application.NewDecisionService(services.DB, decisionEffectsReceiver)
	decisions.SetStaleCheck(a.decisionCardStale)
	collaboration := automation.CollaborationPlatformServices{
		Documents: documentService,
		Artifacts: artifactService,
		Proposals: application.NewProposalService(platformProposalBackend{api: a}, effects),
		AI: application.NewAIAssistantService(
			platformAIProvider{handler: services.AIHandler},
			platformAIConversationBackend{api: a},
			platformAIToolExecutor{handler: services.AIHandler}, effects,
		),
		Notifications:        application.NewNotificationService(services.Notifications),
		NotificationDelivery: application.NewNotificationDeliveryService(platformNotificationDeliveryBackend{db: services.DB, push: services.WebPush}, effects),
		TokenUsage:           application.NewTokenUsageService(services.DB, effects),
		AIQueries:            services.DB,
		TokenUsageQueries:    services.DB,
		Links:                a.Links(),
		Decisions:            decisions,
	}
	decisionEffectsReceiver.recordDelivery = decisions.RecordContextDelivery
	a.decisionWakerOnce.Do(func() { go decisions.RunWaker(context.Background()) })

	registry, err := automation.NewPlatformCapabilityRegistry(a.capabilities)
	if err != nil {
		return fmt.Errorf("create platform registry: %w", err)
	}
	if err := automation.RegisterConfigurationPlatformCapabilities(registry, configuration); err != nil {
		return fmt.Errorf("register configuration platform: %w", err)
	}
	if err := automation.RegisterExecutionPlatformCapabilities(registry, execution); err != nil {
		return fmt.Errorf("register execution platform: %w", err)
	}
	if err := automation.RegisterCollaborationPlatformCapabilities(registry, collaboration); err != nil {
		return fmt.Errorf("register collaboration platform: %w", err)
	}
	if err := validatePlatformCapabilityInventory(registry); err != nil {
		return err
	}
	a.platformMu.Lock()
	a.platformCapabilities = registry
	a.workspaceService = workspaceService
	a.platformServices = &PlatformApplicationServices{
		Configuration:   configuration,
		Execution:       execution,
		Collaboration:   collaboration,
		BrowserProfiles: application.NewBrowserProfileService(services.DB, services.Encryptor, effects),
	}
	a.platformMu.Unlock()
	if binder, ok := any(services.HookHandler).(interface{ BindPlatformAPI(*API) }); ok {
		binder.BindPlatformAPI(a)
	}
	if decryptor, ok := any(services.SessionManager).(interface {
		SetSecretDecryptor(func(string, string) (string, error))
	}); ok {
		decryptor.SetSecretDecryptor(services.Encryptor.Decrypt)
	}
	services.ConfigSync.SetSecretEncryptor(services.Encryptor)
	a.configureRestartRecovery(services, questions, effects)
	a.startSessionQuestionMonitor(questions, effects)
	return nil
}

// configureRestartRecovery wires the restart recovery to the live runtime:
// hook turn changes are persisted as they happen, restores go through
// AutoRestoreSession and prompts through the initial-prompt path, which waits
// for the resumed agent to be ready and for any open question.
func (a *API) configureRestartRecovery(services PlatformServices, questions platformSessionQuestions, effects *platformEffects) {
	recovery := newRestartRecovery(services.DB, deployrecord.DefaultPath())
	recovery.restore = a.AutoRestoreSession
	submitter := platformSessionInitialPromptSubmitter{api: a, questions: questions}
	recovery.submit = func(ctx context.Context, sessionID, text string) error {
		services.HookHandler.ExpectSessionInput(sessionID, sessioninput.Expected{
			Text: text, Actor: "system:restart-recovery", ActorType: "system", Via: sessioninput.ViaRestartRecovery,
		})
		return submitter.SubmitInitialSessionPrompt(ctx, sessionID, text)
	}
	recovery.isRunning = services.SessionManager.IsSessionRunning
	recovery.turnState = services.HookHandler.SessionTurnState
	recovery.pendingQuestion = func(ctx context.Context, sessionID string) bool {
		q, _ := questions.PendingQuestion(ctx, sessionID)
		return q != nil
	}
	recovery.publish = func(ctx context.Context, domain, action, aggregateID string, fields map[string]any) {
		effects.auditPayload(ctx, domain, action, nonEmptyAggregateID(aggregateID), application.Actor{Type: "system", ID: "restart-recovery"}, fields)
	}
	milestones := services.HookHandler.milestones
	recovery.turnReason = milestones.turnReason
	recovery.settleOpen = func(ctx context.Context, before time.Time, sessions []database.Session, states map[string]database.SessionRestartState) {
		unresolved, err := services.DB.ListUnresolvedInputEvents(ctx, before)
		if err != nil {
			log.Printf("[Milestones] questions left open by the restart unavailable: %v", err)
		}
		milestones.settleRestart(unresolved, sessions, states)
	}
	milestones.mu.Lock()
	milestones.shuttingDown = recovery.stopping.Load
	milestones.lastInput = services.HookHandler.LastSessionInput
	milestones.persistTurn = services.HookHandler.persistTurn
	milestones.screen = services.SessionManager.ScreenText
	milestones.transcript = services.StructuredView.ReadSessionTranscript
	milestones.status = func(sessionID string) string {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		sess, err := services.DB.GetSession(ctx, sessionID)
		if err != nil || sess == nil {
			return ""
		}
		return sess.Status
	}
	milestones.mu.Unlock()
	services.HookHandler.setTurnObserver(recovery.PersistTurn)
	a.platformMu.Lock()
	a.restartRecovery = recovery
	a.platformMu.Unlock()
}

func (a *API) recovery() *restartRecovery {
	a.platformMu.RLock()
	defer a.platformMu.RUnlock()
	return a.restartRecovery
}

// RestoreSessionsAfterRestart restores the sessions that were live before
// this process started and resumes the ones whose turn the restart cut. It
// returns after the restores; the resume prompts are delivered in the
// background.
func (a *API) RestoreSessionsAfterRestart(ctx context.Context, sessions []database.Session) {
	if recovery := a.recovery(); recovery != nil {
		recovery.RunBoot(ctx, sessions)
		return
	}
	for i := range sessions {
		if err := a.AutoRestoreSession(ctx, &sessions[i]); err != nil {
			log.Printf("[AutoRestore] Failed to restore session %s: %v", sessions[i].ID, err)
		}
	}
}

// SnapshotSessionsForRestart records every running session's turn before the
// shutdown stops them; call it before StopAllForRestart.
func (a *API) SnapshotSessionsForRestart() {
	if recovery := a.recovery(); recovery != nil && a.sessionMgr != nil {
		recovery.SnapshotForShutdown(a.sessionMgr.ListRunningSessions())
	}
}

// WatchDeploys publishes deploys that finish while the server runs (see
// restartRecovery.WatchDeploys) until ctx ends.
func (a *API) WatchDeploys(ctx context.Context) {
	if recovery := a.recovery(); recovery != nil {
		recovery.WatchDeploys(ctx)
	}
}

func (a *API) clearPlatformComposition() {
	if a == nil {
		return
	}
	a.platformMu.Lock()
	a.platformCapabilities = nil
	a.platformServices = nil
	a.platformMu.Unlock()
}

// platformApplicationServices is intentionally package-private: HTTP handlers
// can converge on the same services without exposing mutable composition state
// to transports or external packages.
func (a *API) platformApplicationServices() (*PlatformApplicationServices, bool) {
	if a == nil {
		return nil, false
	}
	a.platformMu.RLock()
	defer a.platformMu.RUnlock()
	if a.platformCapabilities == nil || a.platformServices == nil {
		return nil, false
	}
	copy := *a.platformServices
	return &copy, true
}

func (a *API) PlatformAutomationReadiness() PlatformAutomationReadiness {
	if a == nil {
		return PlatformAutomationReadiness{}
	}
	a.platformMu.RLock()
	registry := a.platformCapabilities
	hasServices := a.platformServices != nil
	a.platformMu.RUnlock()
	if registry == nil || !hasServices {
		return PlatformAutomationReadiness{}
	}
	descriptors := registry.ListForActor(automation.Actor{})
	mutations := 0
	for _, descriptor := range descriptors {
		if descriptor.Mutation {
			mutations++
		}
	}
	readiness := PlatformAutomationReadiness{
		Total: len(descriptors), Mutations: mutations, Reads: len(descriptors) - mutations,
	}
	readiness.Ready = readiness.Total == expectedPlatformCapabilities &&
		readiness.Mutations == expectedPlatformMutations && readiness.Reads == expectedPlatformReads
	return readiness
}

func validatePlatformServices(services PlatformServices) error {
	switch {
	case services.DB == nil:
		return errors.New("platform DB is required")
	case services.Hub == nil:
		return errors.New("platform hub is required")
	case services.SessionManager == nil:
		return errors.New("platform session manager is required")
	case services.ConfigSync == nil:
		return errors.New("platform config syncer is required")
	case services.Encryptor == nil:
		return errors.New("platform encryptor is required")
	case services.HookHandler == nil:
		return errors.New("platform hook handler is required")
	case services.FileHandler == nil || services.GitHandler == nil || services.VoiceHandler == nil:
		return errors.New("platform file, git, and voice handlers are required")
	case services.StructuredView == nil:
		return errors.New("platform structured view is required")
	case services.Updater == nil:
		return errors.New("platform updater is required")
	case services.AIHandler == nil:
		return errors.New("platform AI handler is required")
	case services.Notifications == nil:
		return errors.New("platform notification service is required")
	case services.WebPush == nil:
		return errors.New("platform web push service is required")
	case services.ReinitializeAI == nil:
		return errors.New("platform AI reinitializer is required")
	default:
		return nil
	}
}

func validatePlatformCapabilityInventory(registry *automation.PlatformCapabilityRegistry) error {
	descriptors := registry.ListForActor(automation.Actor{})
	reads := 0
	names := make(map[application.CapabilityName]struct{}, len(descriptors))
	for _, descriptor := range descriptors {
		if _, duplicate := names[descriptor.Name]; duplicate {
			return fmt.Errorf("duplicate platform capability %s", descriptor.Name)
		}
		names[descriptor.Name] = struct{}{}
		if !descriptor.Mutation {
			reads++
		}
	}
	mutations := len(descriptors) - reads
	if len(descriptors) != expectedPlatformCapabilities || reads != expectedPlatformReads || mutations != expectedPlatformMutations {
		return fmt.Errorf("platform capability inventory mismatch: total=%d reads=%d mutations=%d", len(descriptors), reads, mutations)
	}
	return nil
}

type platformAIReinitializer struct{ callback func() }

func (r platformAIReinitializer) ReinitializeAI(context.Context) {
	if r.callback != nil {
		r.callback()
	}
}
