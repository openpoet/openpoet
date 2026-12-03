package application

import (
	"context"
	"database/sql"
	"encoding/json"
	"path/filepath"
	"strings"

	"openpoet/internal/database"
	"openpoet/internal/sessionmeta"
)

type ProjectStore interface {
	ListProjects(context.Context) ([]database.Project, error)
	GetProject(context.Context, int64) (*database.Project, error)
	CreateProject(context.Context, *database.Project) error
	UpdateProject(context.Context, *database.Project) error
	DeleteProject(context.Context, int64) error
}

type ProjectCredentialEncryptor interface {
	Encrypt(string) (encrypted string, iv string, err error)
}

type ProjectPathValidator interface {
	ValidateProjectPath(context.Context, string, string) error
}

type ProjectChange struct {
	Action  string
	Project *database.Project
	ID      int64
}

type ProjectEffects interface {
	PublishProjectChange(ProjectChange)
}

type ProjectService struct {
	store     ProjectStore
	encryptor ProjectCredentialEncryptor
	effects   ProjectEffects
	paths     ProjectPathValidator
	runtime   *RuntimeSettingsValidator
}

// SetRuntimeSettingsValidator makes project saves check the backend config's
// model and effort against the harness CLI's catalog.
func (s *ProjectService) SetRuntimeSettingsValidator(v *RuntimeSettingsValidator) {
	s.runtime = v
}

// RuntimeSettings returns the validator (nil when not configured).
func (s *ProjectService) RuntimeSettings() *RuntimeSettingsValidator {
	return s.runtime
}

func NewProjectService(store ProjectStore, encryptor ProjectCredentialEncryptor, effects ProjectEffects, paths ...ProjectPathValidator) *ProjectService {
	service := &ProjectService{store: store, encryptor: encryptor, effects: effects}
	if len(paths) > 0 {
		service.paths = paths[0]
	}
	return service
}

func (s *ProjectService) CapabilityServiceName() CapabilityServiceName {
	return CapabilityServiceName("projects")
}

func (s *ProjectService) List(ctx context.Context) ([]database.Project, error) {
	projects, err := s.store.ListProjects(ctx)
	if projects == nil && err == nil {
		projects = []database.Project{}
	}
	return projects, err
}

func (s *ProjectService) Get(ctx context.Context, id int64) (*database.Project, error) {
	if id <= 0 {
		return nil, validationError("invalid_project_id", "Project ID must be positive")
	}
	project, err := s.store.GetProject(ctx, id)
	if err != nil || project == nil {
		return nil, notFoundError("project_not_found", "Project not found", err)
	}
	return project, nil
}

func (s *ProjectService) Create(ctx context.Context, input database.ProjectInput) (*database.Project, error) {
	project, err := s.projectFromInput(ctx, input, nil)
	if err != nil {
		return nil, err
	}
	if err := s.store.CreateProject(ctx, project); err != nil {
		return nil, err
	}
	s.publish(ProjectChange{Action: "created", Project: project, ID: project.ID})
	return project, nil
}

func (s *ProjectService) Update(ctx context.Context, id int64, input database.ProjectInput) (*database.Project, error) {
	current, err := s.Get(ctx, id)
	if err != nil {
		return nil, err
	}
	project, err := s.projectFromInput(ctx, input, current)
	if err != nil {
		return nil, err
	}
	project.ID = id
	if err := s.store.UpdateProject(ctx, project); err != nil {
		return nil, err
	}
	s.publish(ProjectChange{Action: "updated", Project: project, ID: id})
	return project, nil
}

func (s *ProjectService) Delete(ctx context.Context, id int64) error {
	if _, err := s.Get(ctx, id); err != nil {
		return err
	}
	if err := s.store.DeleteProject(ctx, id); err != nil {
		return err
	}
	s.publish(ProjectChange{Action: "deleted", ID: id})
	return nil
}

type DuplicateProjectCommand struct {
	ProjectID int64
	Overrides database.ProjectInput
}

func (s *ProjectService) Duplicate(ctx context.Context, command DuplicateProjectCommand) (*database.Project, error) {
	original, err := s.Get(ctx, command.ProjectID)
	if err != nil {
		return nil, err
	}
	clone := *original
	clone.ID = 0
	clone.Name = strings.TrimSpace(command.Overrides.Name)
	if clone.Name == "" {
		clone.Name = original.Name + " (Copy)"
	}
	if value := strings.TrimSpace(command.Overrides.Path); value != "" {
		clone.Path = value
	}
	if value := strings.TrimSpace(command.Overrides.Type); value != "" {
		clone.Type = value
	}
	if value := strings.TrimSpace(command.Overrides.Backend); value != "" {
		clone.Backend = value
	}
	if value := strings.TrimSpace(command.Overrides.BackendConfig); value != "" {
		clone.BackendConfig = value
	} else if clone.Backend != original.Backend {
		clone.BackendConfig = "{}"
	}
	if value := strings.TrimSpace(command.Overrides.TaskAutoApproveVerification); value != "" {
		clone.TaskAutoApproveVerification = value
	}
	clone.BackendConfig = normalizeProjectBackendConfig(clone.Backend, clone.BackendConfig)
	if command.Overrides.SSHCredential != "" {
		if err := s.encryptCredential(&clone, command.Overrides.SSHCredential); err != nil {
			return nil, err
		}
	}
	if err := validateProject(&clone); err != nil {
		return nil, err
	}
	if err := s.validatePath(ctx, clone.Path, clone.Type); err != nil {
		return nil, err
	}
	if err := s.store.CreateProject(ctx, &clone); err != nil {
		return nil, err
	}
	s.publish(ProjectChange{Action: "created", Project: &clone, ID: clone.ID})
	return &clone, nil
}

func (s *ProjectService) projectFromInput(ctx context.Context, input database.ProjectInput, current *database.Project) (*database.Project, error) {
	project := &database.Project{}
	if current != nil {
		*project = *current
	}
	project.Name = strings.TrimSpace(input.Name)
	project.Path = strings.TrimSpace(input.Path)
	project.Type = strings.TrimSpace(input.Type)
	project.ToolPolicy = input.ToolPolicy
	project.SkillPolicy = input.SkillPolicy
	project.DangerouslySkipPermissions = input.DangerouslySkipPermissions
	if input.TaskAutoApproveVerification != "" || current == nil {
		project.TaskAutoApproveVerification = strings.TrimSpace(input.TaskAutoApproveVerification)
	}
	if project.TaskAutoApproveVerification == "" {
		project.TaskAutoApproveVerification = "inherit"
	}
	if input.CoordinatorMode != "" || current == nil {
		project.CoordinatorMode = strings.TrimSpace(input.CoordinatorMode)
	}
	if project.CoordinatorMode == "" {
		project.CoordinatorMode = "off"
	}
	if input.ConflictPolicy != "" || current == nil {
		project.ConflictPolicy = strings.TrimSpace(input.ConflictPolicy)
	}
	if project.ConflictPolicy == "" {
		project.ConflictPolicy = "observe"
	}
	if input.Backend != "" || current == nil {
		project.Backend = strings.TrimSpace(input.Backend)
	}
	if project.Backend == "" {
		project.Backend = "claude_code"
	}
	if input.BackendConfig != "" || current == nil {
		project.BackendConfig = input.BackendConfig
	} else if current != nil && project.Backend != current.Backend {
		// Backend settings are not portable. In particular, retaining a Codex
		// model while switching to Claude Code makes the session metadata claim a
		// GPT model even though Claude silently starts its account default.
		project.BackendConfig = "{}"
	}
	project.BackendConfig = normalizeProjectBackendConfig(project.Backend, project.BackendConfig)
	if project.Type != "remote" && project.Path != "" {
		if absolute, err := filepath.Abs(project.Path); err == nil {
			project.Path = absolute
		}
	}
	if project.Type == "remote" {
		project.SSHHost = sql.NullString{String: strings.TrimSpace(input.SSHHost), Valid: strings.TrimSpace(input.SSHHost) != ""}
		project.SSHPort = sql.NullInt64{Int64: int64(input.SSHPort), Valid: input.SSHPort > 0}
		project.SSHUser = sql.NullString{String: strings.TrimSpace(input.SSHUser), Valid: strings.TrimSpace(input.SSHUser) != ""}
		project.SSHAuthType = sql.NullString{String: strings.TrimSpace(input.SSHAuthType), Valid: strings.TrimSpace(input.SSHAuthType) != ""}
		if input.SSHCredential != "" {
			if err := s.encryptCredential(project, input.SSHCredential); err != nil {
				return nil, err
			}
		}
	}
	if err := validateProject(project); err != nil {
		return nil, err
	}
	if err := s.validateRuntimeSettings(ctx, project, current); err != nil {
		return nil, err
	}
	if projectLocationChanged(project, current) {
		if err := s.validatePath(ctx, project.Path, project.Type); err != nil {
			return nil, err
		}
	}
	return project, nil
}

// projectLocationChanged reports whether an update moves the project (path,
// type or SSH target). Only then is the path checked again: a project whose
// directory is gone must still accept unrelated edits such as model/effort.
func projectLocationChanged(project, current *database.Project) bool {
	if current == nil {
		return true
	}
	if project.Path != current.Path || project.Type != current.Type {
		return true
	}
	return project.Type == "remote" &&
		(project.SSHHost != current.SSHHost || project.SSHPort != current.SSHPort || project.SSHUser != current.SSHUser)
}

// validateRuntimeSettings checks the backend config's model and effort when
// they change (or the backend does), so an unchanged legacy value never
// blocks an unrelated edit.
func (s *ProjectService) validateRuntimeSettings(ctx context.Context, project, current *database.Project) error {
	next := sessionmeta.FromProjectConfig(project.Backend, project.BackendConfig)
	if current != nil && current.Backend == project.Backend {
		previous := sessionmeta.FromProjectConfig(current.Backend, current.BackendConfig)
		if previous.Model == next.Model && previous.Effort == next.Effort {
			return nil
		}
	}
	if next.Model == "" && next.Effort == "" {
		return nil
	}
	if next.Model != "" && !sessionmeta.Explicit(next.Model) {
		return runtimeSettingError("model must be an explicit model id; %q hands the choice to the CLI's account default (leave it empty to use the global default)", next.Model)
	}
	if next.Effort != "" && !sessionmeta.Explicit(next.Effort) {
		return runtimeSettingError("effort must be an explicit level; %q hands the choice to the CLI's account default (leave it empty to use the global default)", next.Effort)
	}
	if s.runtime == nil {
		return nil
	}
	check := RuntimeSettingsCheck{Backend: project.Backend, Harness: next.Harness, Model: next.Model, Effort: next.Effort, Remote: project.Type == "remote"}
	if check.Model == "" && check.Effort != "" && next.Harness != "claude_code/openai" {
		check.Model = s.runtime.Defaults(ctx, project.Backend).Model // the effort must suit the model it will run with
	}
	return s.runtime.Validate(ctx, check)
}

// normalizeProjectBackendConfig enforces the persisted project boundary between
// harnesses. Claude Code settings are accepted only when an explicit supported
// provider is present, so a stale Codex backend config cannot leak into it.
func normalizeProjectBackendConfig(backend, raw string) string {
	if strings.TrimSpace(backend) == "claude_code" {
		var input struct {
			Provider         string `json:"provider"`
			ProviderConfigID int64  `json:"provider_config_id,omitempty"`
			Model            string `json:"model,omitempty"`
			SmallModel       string `json:"small_model,omitempty"`
			ReasoningEffort  string `json:"reasoning_effort,omitempty"`
			LegacyEffort     string `json:"effort,omitempty"`
		}
		if json.Unmarshal([]byte(raw), &input) != nil {
			return "{}"
		}
		input.Provider = strings.ToLower(strings.TrimSpace(input.Provider))
		input.Model = strings.TrimSpace(input.Model)
		input.SmallModel = strings.TrimSpace(input.SmallModel)
		input.ReasoningEffort = strings.ToLower(strings.TrimSpace(input.ReasoningEffort))
		if input.ReasoningEffort == "" {
			input.ReasoningEffort = strings.ToLower(strings.TrimSpace(input.LegacyEffort))
		}
		input.LegacyEffort = ""
		switch input.Provider {
		case "anthropic":
			input.ProviderConfigID = 0
			input.SmallModel = ""
		case "openai", "openai_oauth":
			input.Provider = "openai_oauth"
			if input.ProviderConfigID <= 0 || input.Model == "" {
				return "{}"
			}
		default:
			return "{}"
		}
		encoded, err := json.Marshal(input)
		if err != nil {
			return "{}"
		}
		return string(encoded)
	}
	if strings.TrimSpace(raw) == "" {
		return "{}"
	}
	return raw
}

func (s *ProjectService) validatePath(ctx context.Context, path, projectType string) error {
	if s.paths == nil {
		return nil
	}
	if err := s.paths.ValidateProjectPath(ctx, path, projectType); err != nil {
		return validationError("invalid_project_path", err.Error())
	}
	return nil
}

func (s *ProjectService) encryptCredential(project *database.Project, credential string) error {
	if s.encryptor == nil {
		return validationError("credential_encryptor_unavailable", "Credential encryptor is unavailable")
	}
	encrypted, iv, err := s.encryptor.Encrypt(credential)
	if err != nil {
		return err
	}
	project.SSHCredentialEncrypted = sql.NullString{String: encrypted, Valid: true}
	project.SSHCredentialIV = sql.NullString{String: iv, Valid: true}
	return nil
}

func validateProject(project *database.Project) error {
	if project.Name == "" {
		return validationError("project_name_required", "Project name is required")
	}
	if project.Path == "" {
		return validationError("project_path_required", "Project path is required")
	}
	if project.Type != "local" && project.Type != "remote" {
		return validationError("invalid_project_type", "Project type must be local or remote")
	}
	switch project.Backend {
	case "claude_code", "copilot", "acp", "codex", "opencode", "antigravity":
	default:
		return validationError("invalid_project_backend", "Unsupported project backend")
	}
	switch project.TaskAutoApproveVerification {
	case "inherit", "enabled", "disabled":
	default:
		return validationError("invalid_task_auto_approve_verification", "Task verification auto-approval must be inherit, enabled, or disabled")
	}
	switch project.CoordinatorMode {
	case "", "off", "observe", "assist", "delegate":
	default:
		return validationError("invalid_coordinator_mode", "Coordinator mode must be off, observe, assist, or delegate")
	}
	switch project.ConflictPolicy {
	case "", "observe", "warn", "gate", "enforce":
	default:
		return validationError("invalid_conflict_policy", "Conflict policy must be observe, warn, gate, or enforce")
	}
	return nil
}

func (s *ProjectService) publish(change ProjectChange) {
	if s.effects != nil {
		s.effects.PublishProjectChange(change)
	}
}
