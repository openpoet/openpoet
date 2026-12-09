package mcp

import (
	"encoding/json"
	"fmt"
	"net/url"
	"strings"
)

// decisionToolNames are the tools a session uses to put questions to the
// person through the decision queue. The server makes the calling session
// the owner of the card (session bearer); no argument names it.
var decisionToolNames = map[string]bool{
	"openpoet_ask_decision":    true,
	"openpoet_list_decisions":  true,
	"openpoet_get_decision":    true,
	"openpoet_update_decision": true,
	"openpoet_cancel_decision": true,
}

type decisionOptionView struct {
	ID          string `json:"id"`
	Label       string `json:"label"`
	Consequence string `json:"consequence"`
}

type decisionAnswerToolView struct {
	Kind        string `json:"kind"`
	OptionID    string `json:"option_id"`
	OptionLabel string `json:"option_label"`
	Text        string `json:"text"`
	FromAudio   bool   `json:"from_audio"`
	Channel     string `json:"channel"`
	CreatedAt   string `json:"created_at"`
}

type decisionCardToolView struct {
	ID           string                   `json:"id"`
	Ref          string                   `json:"ref"`
	Question     string                   `json:"question"`
	Kind         string                   `json:"kind"`
	Options      []decisionOptionView     `json:"options"`
	Recommended  string                   `json:"recommended"`
	Urgency      string                   `json:"urgency"`
	Effort       string                   `json:"effort"`
	DueAt        string                   `json:"due_at"`
	Overdue      bool                     `json:"overdue"`
	Blocks       string                   `json:"blocks"`
	Authorizes   string                   `json:"authorizes"`
	Status       string                   `json:"status"`
	CancelReason string                   `json:"cancel_reason"`
	Version      int64                    `json:"version"`
	Answers      []decisionAnswerToolView `json:"answers"`
}

func executeDecisionTool(client *APIClient, name string, params map[string]interface{}) (string, error) {
	switch name {
	case "openpoet_ask_decision":
		payload := map[string]any{}
		for _, key := range []string{"question", "context", "kind", "urgency", "effort", "deadline", "blocked", "authorizes", "link", "artifact_id", "front", "dedupe_key"} {
			if value := stringParam(params, key); value != "" {
				payload[key] = value
			}
		}
		if recommended := params["recommended"]; recommended != nil {
			payload["recommended"] = fmt.Sprint(recommended)
		}
		if options, ok := params["options"].([]interface{}); ok && len(options) > 0 {
			payload["options"] = options
		}
		body, _ := json.Marshal(payload)
		response, err := client.Post("/api/decisions", string(body))
		if err != nil {
			return "", artifactAPIError(err)
		}
		var result struct {
			Card     decisionCardToolView `json:"card"`
			Created  bool                 `json:"created"`
			Position int                  `json:"position"`
		}
		if err := json.Unmarshal(response, &result); err != nil {
			return string(response), nil
		}
		what := "Asked"
		if !result.Created {
			what = "Already open (same dedupe_key; changes applied)"
		}
		where := fmt.Sprintf("position %d in the queue", result.Position)
		if result.Card.Status == "on_desk" {
			where = "on the desk now"
		}
		return fmt.Sprintf("%s: %s (%s), %s. The answer arrives in this session as a message starting with \"[OpenPoet decision %s answered]\"; "+
			"keep working on what does not depend on it. Read it any time with get_decision %s.", what, result.Card.Ref, result.Card.Urgency, where, result.Card.Ref, result.Card.Ref), nil

	case "openpoet_list_decisions":
		path := "/api/decisions"
		if status := stringParam(params, "status"); status != "" {
			path += "?status=" + url.QueryEscape(status)
		}
		response, err := client.Get(path)
		if err != nil {
			return "", artifactAPIError(err)
		}
		var result struct {
			Cards []decisionCardToolView `json:"cards"`
		}
		if err := json.Unmarshal(response, &result); err != nil {
			return string(response), nil
		}
		if len(result.Cards) == 0 {
			return "This session has no decision cards with that status.", nil
		}
		var sb strings.Builder
		fmt.Fprintf(&sb, "%d decision card(s):\n", len(result.Cards))
		for _, card := range result.Cards {
			fmt.Fprintf(&sb, "- %s [%s, %s/%s] %s", card.Ref, card.Status, card.Urgency, card.Effort, card.Question)
			if answer := firstDecisionAnswer(card); answer != "" {
				fmt.Fprintf(&sb, " -> %s", answer)
			}
			sb.WriteString("\n")
		}
		return sb.String(), nil

	case "openpoet_get_decision":
		ref := stringParam(params, "ref")
		if ref == "" {
			return "", fmt.Errorf("ref is required (D-N or the card id)")
		}
		response, err := client.Get("/api/decisions/" + url.PathEscape(ref))
		if err != nil {
			return "", artifactAPIError(err)
		}
		var card decisionCardToolView
		if err := json.Unmarshal(response, &card); err != nil {
			return string(response), nil
		}
		return formatDecisionCard(card), nil

	case "openpoet_update_decision":
		ref := stringParam(params, "ref")
		if ref == "" {
			return "", fmt.Errorf("ref is required (D-N or the card id)")
		}
		payload := map[string]any{}
		for _, key := range []string{"urgency", "deadline", "context", "blocked"} {
			if value, ok := params[key].(string); ok {
				payload[key] = value
			}
		}
		body, _ := json.Marshal(payload)
		response, err := client.Patch("/api/decisions/"+url.PathEscape(ref), string(body))
		if err != nil {
			return "", artifactAPIError(err)
		}
		var card decisionCardToolView
		if err := json.Unmarshal(response, &card); err != nil {
			return string(response), nil
		}
		return "Updated.\n" + formatDecisionCard(card), nil

	case "openpoet_cancel_decision":
		ref := stringParam(params, "ref")
		if ref == "" {
			return "", fmt.Errorf("ref is required (D-N or the card id)")
		}
		body, _ := json.Marshal(map[string]any{"reason": stringParam(params, "reason")})
		response, err := client.Post("/api/decisions/"+url.PathEscape(ref)+"/cancel", string(body))
		if err != nil {
			return "", artifactAPIError(err)
		}
		var card decisionCardToolView
		if err := json.Unmarshal(response, &card); err != nil {
			return string(response), nil
		}
		return fmt.Sprintf("%s withdrawn: %s", card.Ref, card.CancelReason), nil
	}
	return "", fmt.Errorf("unknown decision tool %s", name)
}

func firstDecisionAnswer(card decisionCardToolView) string {
	for _, answer := range card.Answers {
		if answer.Kind != "answer" {
			continue
		}
		parts := []string{}
		if answer.OptionLabel != "" {
			parts = append(parts, answer.OptionLabel)
		}
		if answer.Text != "" {
			parts = append(parts, fmt.Sprintf("%q", answer.Text))
		}
		return strings.Join(parts, " — ")
	}
	return ""
}

func formatDecisionCard(card decisionCardToolView) string {
	var sb strings.Builder
	fmt.Fprintf(&sb, "%s [%s] %s\nurgency %s, effort %s", card.Ref, card.Status, card.Question, card.Urgency, card.Effort)
	if card.DueAt != "" {
		fmt.Fprintf(&sb, ", deadline %s", card.DueAt)
		if card.Overdue {
			sb.WriteString(" (overdue)")
		}
	}
	sb.WriteString("\n")
	for i, option := range card.Options {
		mark := ""
		if option.ID == card.Recommended {
			mark = " (recommended)"
		}
		fmt.Fprintf(&sb, "  %d. %s%s\n", i+1, option.Label, mark)
	}
	if card.Authorizes != "" {
		fmt.Fprintf(&sb, "Authorizes only: %s\n", card.Authorizes)
	}
	if card.Status == "cancelled" {
		fmt.Fprintf(&sb, "Withdrawn: %s\n", card.CancelReason)
	}
	for _, answer := range card.Answers {
		label := "Answer"
		if answer.Kind == "complement" {
			label = "Complement"
		}
		fmt.Fprintf(&sb, "%s (%s, %s):", label, answer.Channel, answer.CreatedAt)
		if answer.OptionLabel != "" {
			fmt.Fprintf(&sb, " option %s", answer.OptionLabel)
		}
		if answer.Text != "" {
			fmt.Fprintf(&sb, " %q", answer.Text)
		}
		if answer.FromAudio {
			sb.WriteString(" (transcribed audio)")
		}
		sb.WriteString("\n")
	}
	return sb.String()
}
