package automation

import (
	"context"

	"openpoet/internal/application"
	"openpoet/internal/database"
)

// PublicLinks turns an in-app path ("/app/artifact/ab12cd34") into the web
// address a person opens, on the public base URL the instance is configured
// with (the public_base_url setting or OPENPOET_PUBLIC_BASE_URL). It returns
// "" when no public base URL is configured. *application.LinkService
// implements it; the host is never hard-coded here.
type PublicLinks interface {
	Absolute(ctx context.Context, path string) string
}

func publicURL(ctx context.Context, links PublicLinks, path string) string {
	if links == nil {
		return ""
	}
	return links.Absolute(ctx, path)
}

// Results that point at something with a page in the web app carry "link"
// (the in-app path, always set) and "url" (that path on the public base URL;
// empty when none is configured), the same pair the REST API returns.

type artifactAutomationView struct {
	application.ArtifactView
	Link string `json:"link"`
	URL  string `json:"url"`
}

func newArtifactAutomationView(ctx context.Context, links PublicLinks, view application.ArtifactView) artifactAutomationView {
	link := application.ArtifactLinkPath(view.ID, 0)
	return artifactAutomationView{ArtifactView: view, Link: link, URL: publicURL(ctx, links, link)}
}

// artifactPublishAutomationView is what artifacts.create, .update and .patch
// return. Its "artifact" shadows the embedded one so the nested artifact
// carries the link as well.
type artifactPublishAutomationView struct {
	application.ArtifactPublishResult
	Artifact artifactAutomationView `json:"artifact"`
	Link     string                 `json:"link"`
	URL      string                 `json:"url"`
}

func newArtifactPublishAutomationView(ctx context.Context, links PublicLinks, result application.ArtifactPublishResult) artifactPublishAutomationView {
	artifact := newArtifactAutomationView(ctx, links, result.Artifact)
	return artifactPublishAutomationView{ArtifactPublishResult: result, Artifact: artifact, Link: artifact.Link, URL: artifact.URL}
}

type taskAutomationView struct {
	database.ProjectTask
	Link string `json:"link"`
	URL  string `json:"url"`
}

func newTaskAutomationView(ctx context.Context, links PublicLinks, task database.ProjectTask) taskAutomationView {
	link := application.TaskLinkPath(task.ProjectID, task.ID)
	return taskAutomationView{ProjectTask: task, Link: link, URL: publicURL(ctx, links, link)}
}

// allTasksAutomationView keeps the field names tasks.list without a project
// has always answered with.
type allTasksAutomationView struct {
	Tasks   []taskAutomationView `json:"Tasks"`
	Summary map[string]int       `json:"Summary"`
}

// withTaskLinks adds link and url to the task results of the task
// capabilities. Other results pass through unchanged.
func withTaskLinks(ctx context.Context, links PublicLinks, result any) any {
	switch value := result.(type) {
	case *database.ProjectTask:
		if value == nil {
			return result
		}
		return newTaskAutomationView(ctx, links, *value)
	case []database.ProjectTask:
		if value == nil {
			return result
		}
		views := make([]taskAutomationView, len(value))
		for i, task := range value {
			views[i] = newTaskAutomationView(ctx, links, task)
		}
		return views
	case *application.AllTasksResult:
		if value == nil {
			return result
		}
		views := make([]taskAutomationView, len(value.Tasks))
		for i, task := range value.Tasks {
			views[i] = newTaskAutomationView(ctx, links, task)
		}
		return allTasksAutomationView{Tasks: views, Summary: value.Summary}
	default:
		return result
	}
}
