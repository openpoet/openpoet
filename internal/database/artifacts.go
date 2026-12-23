package database

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jmoiron/sqlx"
)

// Artifact is a self-contained interactive HTML document published by an agent
// into the database. Its HTML lives in artifact_versions; this row carries the
// links (project, session, task, conversation) and the current version number.
type Artifact struct {
	ID             string        `db:"id" json:"id"`
	ProjectID      sql.NullInt64 `db:"project_id" json:"-"`
	SessionID      string        `db:"session_id" json:"session_id,omitempty"`
	TaskID         sql.NullInt64 `db:"task_id" json:"-"`
	ConversationID sql.NullInt64 `db:"conversation_id" json:"-"`
	Title          string        `db:"title" json:"title"`
	Summary        string        `db:"summary" json:"summary"`
	CurrentVersion int           `db:"current_version" json:"current_version"`
	Status         string        `db:"status" json:"status"`
	CreatedBy      string        `db:"created_by" json:"created_by"`
	CreatedAt      time.Time     `db:"created_at" json:"created_at"`
	UpdatedAt      time.Time     `db:"updated_at" json:"updated_at"`
	// Review, when set on the way in, makes the new artifact one that waits
	// for the user's decision: CreateArtifact stores it with the artifact. It
	// is not read back here (see GetArtifactReview).
	Review *ArtifactReview `db:"-" json:"-"`
}

// Formats of an artifact version. An HTML version is a complete HTML document;
// a markdown version is the markdown source, rendered when it is shown.
const (
	ArtifactFormatHTML     = "html"
	ArtifactFormatMarkdown = "markdown"
)

// ArtifactVersion is one published version of an artifact: its content (an
// HTML document or markdown source, see Format). Versions are never rewritten
// or deleted.
type ArtifactVersion struct {
	ArtifactID string    `db:"artifact_id" json:"artifact_id"`
	Version    int       `db:"version" json:"version"`
	Format     string    `db:"format" json:"format"`
	Content    string    `db:"content" json:"content,omitempty"`
	SizeBytes  int64     `db:"size_bytes" json:"size_bytes"`
	SHA256     string    `db:"sha256" json:"sha256"`
	ChangeNote string    `db:"change_note" json:"change_note"`
	CreatedBy  string    `db:"created_by" json:"created_by"`
	SessionID  string    `db:"session_id" json:"session_id,omitempty"`
	CreatedAt  time.Time `db:"created_at" json:"created_at"`
	// Questions are the questions this version declares for the reader to
	// answer. They are stored in artifact_questions with the version, and are
	// only set here on the way in (publishing).
	Questions []ArtifactQuestion `db:"-" json:"-"`
	// DecisionExemption, when set on the way in, is stored with the version.
	DecisionExemption *ArtifactDecisionExemption `db:"-" json:"-"`
}

// ArtifactDecisionExemption records that a version was published with text the
// server read as open decisions, because its publisher stated they were
// already made. DecisionsJSON lists the decisions the server found.
type ArtifactDecisionExemption struct {
	ArtifactID    string    `db:"artifact_id"`
	Version       int       `db:"version"`
	Reason        string    `db:"reason"`
	DecisionsJSON string    `db:"decisions_json"`
	CreatedBy     string    `db:"created_by"`
	CreatedAt     time.Time `db:"created_at"`
}

// ArtifactQuestion is one question a version of an artifact declares: a
// single or multiple choice among options, or a free-text question. Answers
// are validated against it, so an answer can only name what was declared.
type ArtifactQuestion struct {
	ArtifactID   string `db:"artifact_id" json:"-"`
	Version      int    `db:"version" json:"-"`
	Position     int    `db:"position" json:"-"`
	QuestionID   string `db:"question_id" json:"id"`
	Type         string `db:"type" json:"type"` // "single", "multi" or "text"
	Prompt       string `db:"prompt" json:"prompt"`
	OptionsJSON  string `db:"options_json" json:"-"`
	AllowComment bool   `db:"allow_comment" json:"comment"`
	// Status is "open" (waits for the person), "deferred" or "decided".
	Status string `db:"status" json:"status"`
	// RecommendedJSON lists the ids of the recommended options ("[]" for
	// none).
	RecommendedJSON string `db:"recommended_json" json:"-"`
}

// ArtifactListItem is an artifact row plus the figures a listing shows.
type ArtifactListItem struct {
	Artifact
	SizeBytes       int64  `db:"size_bytes" json:"size_bytes"`
	Format          string `db:"format" json:"format"`
	OpenAnnotations int    `db:"open_annotations" json:"open_annotations"`
	// ReviewKind and ReviewStatus are empty for a plain document.
	ReviewKind   string `db:"review_kind" json:"-"`
	ReviewStatus string `db:"review_status" json:"-"`
}

// ArtifactFilter narrows ListArtifacts. Zero values mean "any".
type ArtifactFilter struct {
	ProjectID       int64
	SessionID       string
	TaskID          int64
	IncludeArchived bool
	// IncludeReviewed also lists the artifacts that wait for (or got) the
	// user's decision: proposals and verification documents. They are left
	// out by default, because a listing of documents is what callers want.
	IncludeReviewed bool
	Limit           int
}

// ErrArtifactVersionConflict is returned by AppendArtifactVersion when the
// caller's base version is no longer the current one.
var ErrArtifactVersionConflict = errors.New("artifact version conflict")

// ErrArtifactAnswerSuperseded is returned when an answer cannot be reopened
// because its question already has a newer open answer.
var ErrArtifactAnswerSuperseded = errors.New("the question already has a newer open answer")

const artifactColumns = `id, project_id, session_id, task_id, conversation_id, title, summary, current_version, status, created_by, created_at, updated_at`

const artifactVersionMetaColumns = `artifact_id, version, format, size_bytes, sha256, change_note, created_by, session_id, created_at`

// CreateArtifact stores a new artifact together with its version 1.
func (d *DB) CreateArtifact(ctx context.Context, artifact *Artifact, version *ArtifactVersion) error {
	tx, err := d.BeginTxx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	if artifact.Status == "" {
		artifact.Status = "active"
	}
	artifact.CurrentVersion = 1
	version.ArtifactID = artifact.ID
	version.Version = 1
	version.Format = artifactFormatOrDefault(version.Format)
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO artifacts (id, project_id, session_id, task_id, conversation_id, title, summary, current_version, status, created_by)
		 VALUES (?, ?, ?, ?, ?, ?, ?, 1, ?, ?)`,
		artifact.ID, artifact.ProjectID, artifact.SessionID, artifact.TaskID, artifact.ConversationID,
		artifact.Title, artifact.Summary, artifact.Status, artifact.CreatedBy); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO artifact_versions (artifact_id, version, format, content, size_bytes, sha256, change_note, created_by, session_id)
		 VALUES (?, 1, ?, ?, ?, ?, ?, ?, ?)`,
		version.ArtifactID, version.Format, version.Content, version.SizeBytes, version.SHA256, version.ChangeNote,
		version.CreatedBy, version.SessionID); err != nil {
		return err
	}
	if err := insertArtifactQuestions(ctx, tx, artifact.ID, 1, version.Questions); err != nil {
		return err
	}
	if err := insertArtifactDecisionExemption(ctx, tx, artifact.ID, 1, version.DecisionExemption); err != nil {
		return err
	}
	if artifact.Review != nil {
		if err := insertArtifactReview(ctx, tx, artifact.ID, artifact.Review); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func artifactFormatOrDefault(format string) string {
	if format == "" {
		return ArtifactFormatHTML
	}
	return format
}

// insertArtifactQuestions stores the questions a version declares, in the
// transaction that stores the version.
func insertArtifactQuestions(ctx context.Context, tx *sqlx.Tx, artifactID string, version int, questions []ArtifactQuestion) error {
	for position, question := range questions {
		options := question.OptionsJSON
		if options == "" {
			options = "[]"
		}
		status := question.Status
		if status == "" {
			status = "open"
		}
		recommended := question.RecommendedJSON
		if recommended == "" {
			recommended = "[]"
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO artifact_questions (artifact_id, version, position, question_id, type, prompt, options_json, allow_comment, status, recommended_json)
			 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			artifactID, version, position, question.QuestionID, question.Type, question.Prompt, options, question.AllowComment, status, recommended); err != nil {
			return err
		}
	}
	return nil
}

func insertArtifactDecisionExemption(ctx context.Context, tx *sqlx.Tx, artifactID string, version int, exemption *ArtifactDecisionExemption) error {
	if exemption == nil {
		return nil
	}
	_, err := tx.ExecContext(ctx,
		`INSERT INTO artifact_decision_exemptions (artifact_id, version, reason, decisions_json, created_by) VALUES (?, ?, ?, ?, ?)`,
		artifactID, version, exemption.Reason, exemption.DecisionsJSON, exemption.CreatedBy)
	return err
}

// ListArtifactDecisionExemptions returns the exemptions recorded for the
// versions of an artifact.
func (d *DB) ListArtifactDecisionExemptions(ctx context.Context, artifactID string) ([]ArtifactDecisionExemption, error) {
	exemptions := []ArtifactDecisionExemption{}
	err := d.SelectContext(ctx, &exemptions,
		`SELECT artifact_id, version, reason, decisions_json, created_by, created_at
		 FROM artifact_decision_exemptions WHERE artifact_id = ? ORDER BY version`, artifactID)
	return exemptions, err
}

// ListArtifactQuestions returns the questions one version declares, in the
// order they were declared.
func (d *DB) ListArtifactQuestions(ctx context.Context, artifactID string, version int) ([]ArtifactQuestion, error) {
	questions := []ArtifactQuestion{}
	err := d.SelectContext(ctx, &questions,
		`SELECT artifact_id, version, position, question_id, type, prompt, options_json, allow_comment, status, recommended_json
		 FROM artifact_questions WHERE artifact_id = ? AND version = ? ORDER BY position`, artifactID, version)
	return questions, err
}

// GetArtifact returns the artifact row (no HTML).
func (d *DB) GetArtifact(ctx context.Context, id string) (*Artifact, error) {
	var artifact Artifact
	if err := d.GetContext(ctx, &artifact, `SELECT `+artifactColumns+` FROM artifacts WHERE id = ?`, id); err != nil {
		return nil, err
	}
	return &artifact, nil
}

// ListArtifacts returns artifacts matching the filter, most recently updated
// first, without their HTML.
func (d *DB) ListArtifacts(ctx context.Context, filter ArtifactFilter) ([]ArtifactListItem, error) {
	where := []string{"1=1"}
	args := []any{}
	if filter.ProjectID > 0 {
		where = append(where, "a.project_id = ?")
		args = append(args, filter.ProjectID)
	}
	if filter.SessionID != "" {
		where = append(where, "a.session_id = ?")
		args = append(args, filter.SessionID)
	}
	if filter.TaskID > 0 {
		where = append(where, "a.task_id = ?")
		args = append(args, filter.TaskID)
	}
	if !filter.IncludeArchived {
		where = append(where, "a.status != 'archived'")
	}
	if !filter.IncludeReviewed {
		where = append(where, "r.artifact_id IS NULL")
	}
	limit := filter.Limit
	if limit <= 0 || limit > 500 {
		limit = 200
	}
	args = append(args, limit)
	query := `SELECT a.id, a.project_id, a.session_id, a.task_id, a.conversation_id, a.title, a.summary,
			a.current_version, a.status, a.created_by, a.created_at, a.updated_at,
			COALESCE((SELECT v.size_bytes FROM artifact_versions v WHERE v.artifact_id = a.id AND v.version = a.current_version), 0) AS size_bytes,
			COALESCE((SELECT v.format FROM artifact_versions v WHERE v.artifact_id = a.id AND v.version = a.current_version), 'html') AS format,
			(SELECT COUNT(*) FROM artifact_annotations n WHERE n.artifact_id = a.id AND n.status = 'open') AS open_annotations,
			COALESCE(r.kind, '') AS review_kind, COALESCE(r.status, '') AS review_status
		FROM artifacts a LEFT JOIN artifact_reviews r ON r.artifact_id = a.id
		WHERE ` + strings.Join(where, " AND ") + `
		ORDER BY a.updated_at DESC, a.id
		LIMIT ?`
	items := []ArtifactListItem{}
	err := d.SelectContext(ctx, &items, query, args...)
	return items, err
}

// FindRecentArtifactByContent returns the newest active artifact that the
// session created within the window with this title and whose first version
// has this hash, or nil when there is none.
func (d *DB) FindRecentArtifactByContent(ctx context.Context, sessionID, title, sha256 string, window time.Duration) (*Artifact, error) {
	if sessionID == "" || sha256 == "" {
		return nil, nil
	}
	var artifact Artifact
	err := d.GetContext(ctx, &artifact,
		`SELECT `+artifactColumns+` FROM artifacts
		 WHERE session_id = ? AND title = ? AND status = 'active'
		   AND created_at >= datetime('now', ?)
		   AND EXISTS (SELECT 1 FROM artifact_versions v WHERE v.artifact_id = artifacts.id AND v.version = 1 AND v.sha256 = ?)
		 ORDER BY created_at DESC, id LIMIT 1`,
		sessionID, title, fmt.Sprintf("-%d seconds", int(window.Seconds())), sha256)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &artifact, nil
}

// ListArtifactVersions returns every version of an artifact, newest first,
// without the HTML.
func (d *DB) ListArtifactVersions(ctx context.Context, artifactID string) ([]ArtifactVersion, error) {
	versions := []ArtifactVersion{}
	err := d.SelectContext(ctx, &versions,
		`SELECT `+artifactVersionMetaColumns+` FROM artifact_versions WHERE artifact_id = ? ORDER BY version DESC`, artifactID)
	return versions, err
}

// GetArtifactVersion returns one version with its HTML.
func (d *DB) GetArtifactVersion(ctx context.Context, artifactID string, version int) (*ArtifactVersion, error) {
	var v ArtifactVersion
	if err := d.GetContext(ctx, &v,
		`SELECT `+artifactVersionMetaColumns+`, content FROM artifact_versions WHERE artifact_id = ? AND version = ?`,
		artifactID, version); err != nil {
		return nil, err
	}
	return &v, nil
}

// AppendArtifactVersion publishes a new version. baseVersion > 0 must equal the
// current version, otherwise ErrArtifactVersionConflict is returned and nothing
// is written. HTML identical to the current version is not stored again: the
// current version number is returned with created=false. The returned artifact
// reflects the state after the call (also on a conflict, so the caller can
// report the current version).
func (d *DB) AppendArtifactVersion(ctx context.Context, artifactID string, baseVersion int, version *ArtifactVersion) (artifact *Artifact, created bool, err error) {
	tx, err := d.BeginTxx(ctx, nil)
	if err != nil {
		return nil, false, err
	}
	defer tx.Rollback()

	var current Artifact
	if err := tx.GetContext(ctx, &current, `SELECT `+artifactColumns+` FROM artifacts WHERE id = ?`, artifactID); err != nil {
		return nil, false, err
	}
	if baseVersion > 0 && baseVersion != current.CurrentVersion {
		return &current, false, ErrArtifactVersionConflict
	}
	version.Format = artifactFormatOrDefault(version.Format)
	var latest struct {
		SHA256 string `db:"sha256"`
		Format string `db:"format"`
	}
	if err := tx.GetContext(ctx, &latest,
		`SELECT sha256, format FROM artifact_versions WHERE artifact_id = ? AND version = ?`, artifactID, current.CurrentVersion); err != nil {
		return nil, false, err
	}
	if latest.SHA256 != "" && latest.SHA256 == version.SHA256 && latest.Format == version.Format {
		return &current, false, nil
	}

	next := current.CurrentVersion + 1
	version.ArtifactID = artifactID
	version.Version = next
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO artifact_versions (artifact_id, version, format, content, size_bytes, sha256, change_note, created_by, session_id)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		artifactID, next, version.Format, version.Content, version.SizeBytes, version.SHA256, version.ChangeNote,
		version.CreatedBy, version.SessionID); err != nil {
		return nil, false, err
	}
	if err := insertArtifactQuestions(ctx, tx, artifactID, next, version.Questions); err != nil {
		return nil, false, err
	}
	if err := insertArtifactDecisionExemption(ctx, tx, artifactID, next, version.DecisionExemption); err != nil {
		return nil, false, err
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE artifacts SET current_version = ?, updated_at = CURRENT_TIMESTAMP WHERE id = ?`, next, artifactID); err != nil {
		return nil, false, err
	}
	if err := tx.GetContext(ctx, &current, `SELECT `+artifactColumns+` FROM artifacts WHERE id = ?`, artifactID); err != nil {
		return nil, false, err
	}
	if err := tx.Commit(); err != nil {
		return nil, false, err
	}
	return &current, true, nil
}

// UpdateArtifactMeta changes the title, summary and/or status. Nil fields are
// left as they are.
func (d *DB) UpdateArtifactMeta(ctx context.Context, artifactID string, title, summary, status *string) error {
	sets := []string{}
	args := []any{}
	if title != nil {
		sets = append(sets, "title = ?")
		args = append(args, *title)
	}
	if summary != nil {
		sets = append(sets, "summary = ?")
		args = append(args, *summary)
	}
	if status != nil {
		sets = append(sets, "status = ?")
		args = append(args, *status)
	}
	if len(sets) == 0 {
		return nil
	}
	sets = append(sets, "updated_at = CURRENT_TIMESTAMP")
	args = append(args, artifactID)
	result, err := d.ExecContext(ctx, `UPDATE artifacts SET `+strings.Join(sets, ", ")+` WHERE id = ?`, args...)
	if err != nil {
		return err
	}
	if affected, _ := result.RowsAffected(); affected == 0 {
		return sql.ErrNoRows
	}
	return nil
}

// ArtifactAnnotation is a note the user attached to a text range or an element
// of one artifact version. The agent reads the open ones and resolves them.
type ArtifactAnnotation struct {
	ID             int64        `db:"id" json:"id"`
	ArtifactID     string       `db:"artifact_id" json:"artifact_id"`
	Version        int          `db:"version" json:"version"`
	AnchorJSON     string       `db:"anchor_json" json:"-"`
	Quote          string       `db:"quote" json:"quote"`
	Body           string       `db:"body" json:"body"`
	Status         string       `db:"status" json:"status"`
	ResolutionNote string       `db:"resolution_note" json:"resolution_note"`
	ResolvedBy     string       `db:"resolved_by" json:"resolved_by"`
	ResolvedAt     sql.NullTime `db:"resolved_at" json:"-"`
	CreatedBy      string       `db:"created_by" json:"created_by"`
	CreatedAt      time.Time    `db:"created_at" json:"created_at"`
	// Kind is "note" (a free note on a text range or element) or "answer" (the
	// reader's answer to a question the artifact declares). For an answer,
	// QuestionID names the question and AnswerJSON holds what was chosen.
	Kind       string       `db:"kind" json:"kind"`
	QuestionID string       `db:"question_id" json:"question_id,omitempty"`
	AnswerJSON string       `db:"answer_json" json:"-"`
	UpdatedAt  sql.NullTime `db:"updated_at" json:"-"`
	// SentAt is when "Send to agent" last announced this annotation to a
	// session, and SentSessionID is that session. Both are empty for an
	// annotation the agent has not been told about, and are cleared when the
	// annotation changes afterwards (an answer replaced, a resolved one
	// reopened): what was announced is no longer what is stored.
	SentAt        sql.NullTime `db:"sent_at" json:"-"`
	SentSessionID string       `db:"sent_session_id" json:"-"`
}

// Annotation kinds.
const (
	ArtifactAnnotationKindNote   = "note"
	ArtifactAnnotationKindAnswer = "answer"
)

const artifactAnnotationColumns = `id, artifact_id, version, anchor_json, quote, body, status, resolution_note, resolved_by, resolved_at, created_by, created_at, kind, question_id, answer_json, updated_at, sent_at, sent_session_id`

// CreateArtifactAnnotation stores an open annotation and sets its ID.
func (d *DB) CreateArtifactAnnotation(ctx context.Context, annotation *ArtifactAnnotation) error {
	if annotation.AnchorJSON == "" {
		annotation.AnchorJSON = "{}"
	}
	annotation.Status = "open"
	result, err := d.ExecContext(ctx,
		`INSERT INTO artifact_annotations (artifact_id, version, anchor_json, quote, body, status, created_by)
		 VALUES (?, ?, ?, ?, ?, 'open', ?)`,
		annotation.ArtifactID, annotation.Version, annotation.AnchorJSON, annotation.Quote, annotation.Body, annotation.CreatedBy)
	if err != nil {
		return err
	}
	annotation.ID, err = result.LastInsertId()
	return err
}

// GetArtifactAnnotation returns one annotation by ID.
func (d *DB) GetArtifactAnnotation(ctx context.Context, id int64) (*ArtifactAnnotation, error) {
	var annotation ArtifactAnnotation
	if err := d.GetContext(ctx, &annotation,
		`SELECT `+artifactAnnotationColumns+` FROM artifact_annotations WHERE id = ?`, id); err != nil {
		return nil, err
	}
	return &annotation, nil
}

// ListArtifactAnnotations returns an artifact's annotations in creation order.
// status "" returns all of them; otherwise only "open" or "resolved".
func (d *DB) ListArtifactAnnotations(ctx context.Context, artifactID, status string) ([]ArtifactAnnotation, error) {
	annotations := []ArtifactAnnotation{}
	query := `SELECT ` + artifactAnnotationColumns + ` FROM artifact_annotations WHERE artifact_id = ?`
	args := []any{artifactID}
	if status != "" {
		query += ` AND status = ?`
		args = append(args, status)
	}
	query += ` ORDER BY id`
	err := d.SelectContext(ctx, &annotations, query, args...)
	return annotations, err
}

// CountOpenArtifactAnnotations returns how many annotations of an artifact are
// still open.
func (d *DB) CountOpenArtifactAnnotations(ctx context.Context, artifactID string) (int, error) {
	var count int
	err := d.GetContext(ctx, &count,
		`SELECT COUNT(*) FROM artifact_annotations WHERE artifact_id = ? AND status = 'open'`, artifactID)
	return count, err
}

// ResolveArtifactAnnotation marks an annotation resolved, recording who
// resolved it and their note. Resolving an already resolved annotation updates
// the note and resolver.
func (d *DB) ResolveArtifactAnnotation(ctx context.Context, id int64, note, resolvedBy string) error {
	result, err := d.ExecContext(ctx,
		`UPDATE artifact_annotations SET status = 'resolved', resolution_note = ?, resolved_by = ?, resolved_at = CURRENT_TIMESTAMP WHERE id = ?`,
		note, resolvedBy, id)
	if err != nil {
		return err
	}
	if affected, _ := result.RowsAffected(); affected == 0 {
		return sql.ErrNoRows
	}
	return nil
}

// MarkArtifactAnnotationsSent records that the given annotations of an
// artifact were announced to a session just now. Only open annotations are
// marked: one resolved in the meantime needs nothing from the agent. It returns
// how many were marked.
func (d *DB) MarkArtifactAnnotationsSent(ctx context.Context, artifactID string, ids []int64, sessionID string) (int, error) {
	if len(ids) == 0 {
		return 0, nil
	}
	query, args, err := sqlx.In(
		`UPDATE artifact_annotations SET sent_at = CURRENT_TIMESTAMP, sent_session_id = ?
		 WHERE artifact_id = ? AND status = 'open' AND id IN (?)`, sessionID, artifactID, ids)
	if err != nil {
		return 0, err
	}
	result, err := d.ExecContext(ctx, d.Rebind(query), args...)
	if err != nil {
		return 0, err
	}
	affected, err := result.RowsAffected()
	return int(affected), err
}

// ReopenArtifactAnnotation puts a resolved annotation back to open and clears
// its resolution. It also clears the record of having been sent to the agent:
// the agent already dealt with what it was told, and has not been told that
// the annotation is open again. Reopening one that is already open changes
// nothing.
func (d *DB) ReopenArtifactAnnotation(ctx context.Context, id int64) error {
	result, err := d.ExecContext(ctx,
		`UPDATE artifact_annotations SET status = 'open', resolution_note = '', resolved_by = '', resolved_at = NULL,
			sent_at = CASE WHEN status = 'resolved' THEN NULL ELSE sent_at END,
			sent_session_id = CASE WHEN status = 'resolved' THEN '' ELSE sent_session_id END
		 WHERE id = ?`, id)
	if err != nil {
		// A question has one open answer: an older answer cannot be reopened
		// while a newer one is open.
		if strings.Contains(err.Error(), "UNIQUE constraint failed") {
			return ErrArtifactAnswerSuperseded
		}
		return err
	}
	if affected, _ := result.RowsAffected(); affected == 0 {
		return sql.ErrNoRows
	}
	return nil
}

// UpsertArtifactAnswers stores the reader's answers to questions: all of them
// or none. There is at most one open answer per question of an artifact:
// answering again replaces it (keeping its id, and no longer marked as sent to
// the agent, which was told about the previous answer), and an answer the agent
// already resolved is left as the record it is while a new open one is
// created. It sets each annotation's ID.
func (d *DB) UpsertArtifactAnswers(ctx context.Context, answers []*ArtifactAnnotation) error {
	tx, err := d.BeginTxx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, answer := range answers {
		if err := upsertArtifactAnswer(ctx, tx, answer); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func upsertArtifactAnswer(ctx context.Context, tx *sqlx.Tx, answer *ArtifactAnnotation) error {
	if answer.AnchorJSON == "" {
		answer.AnchorJSON = "{}"
	}
	answer.Kind = ArtifactAnnotationKindAnswer
	answer.Status = "open"
	var existing int64
	err := tx.GetContext(ctx, &existing,
		`SELECT id FROM artifact_annotations WHERE artifact_id = ? AND question_id = ? AND kind = 'answer' AND status = 'open'`,
		answer.ArtifactID, answer.QuestionID)
	switch {
	case err == nil:
		answer.ID = existing
		_, err = tx.ExecContext(ctx,
			`UPDATE artifact_annotations SET version = ?, anchor_json = ?, quote = ?, body = ?, answer_json = ?, created_by = ?, updated_at = CURRENT_TIMESTAMP,
				sent_at = NULL, sent_session_id = '' WHERE id = ?`,
			answer.Version, answer.AnchorJSON, answer.Quote, answer.Body, answer.AnswerJSON, answer.CreatedBy, existing)
		return err
	case errors.Is(err, sql.ErrNoRows):
		result, err := tx.ExecContext(ctx,
			`INSERT INTO artifact_annotations (artifact_id, version, anchor_json, quote, body, status, created_by, kind, question_id, answer_json)
			 VALUES (?, ?, ?, ?, ?, 'open', ?, 'answer', ?, ?)`,
			answer.ArtifactID, answer.Version, answer.AnchorJSON, answer.Quote, answer.Body, answer.CreatedBy, answer.QuestionID, answer.AnswerJSON)
		if err != nil {
			return err
		}
		answer.ID, err = result.LastInsertId()
		return err
	default:
		return err
	}
}

// DeleteOpenArtifactAnswer withdraws the open answer to one question. Only an
// open answer can be withdrawn: one the agent resolved is part of the record.
// It returns sql.ErrNoRows when there is no open answer.
func (d *DB) DeleteOpenArtifactAnswer(ctx context.Context, artifactID, questionID string) error {
	result, err := d.ExecContext(ctx,
		`DELETE FROM artifact_annotations WHERE artifact_id = ? AND question_id = ? AND kind = 'answer' AND status = 'open'`,
		artifactID, questionID)
	if err != nil {
		return err
	}
	if affected, _ := result.RowsAffected(); affected == 0 {
		return sql.ErrNoRows
	}
	return nil
}
