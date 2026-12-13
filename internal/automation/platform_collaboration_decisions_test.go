package automation

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"openpoet/internal/application"
	"openpoet/internal/database"
)

func newDecisionExecutor(t *testing.T) *decisionCollaborationExecutor {
	t.Helper()
	db, err := database.New(filepath.Join(t.TempDir(), "decisions.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return &decisionCollaborationExecutor{service: application.NewDecisionService(db, nil)}
}

func runDecisionCommand(t *testing.T, executor *decisionCollaborationExecutor, handler, payload string, actor application.Actor) (any, error) {
	t.Helper()
	command, err := executor.Validate(context.Background(), PlatformExecutionInput{
		Capability: application.CapabilityName(handler), Handler: application.CapabilityHandler(handler),
		Target: json.RawMessage(`{}`), Payload: json.RawMessage(payload),
	})
	if err != nil {
		return nil, err
	}
	return command.Execute(context.Background(), application.ActionAuthorization{Actor: actor, Reason: "test", Approved: true, ApprovedBy: actor.ID})
}

func TestDecisionCapabilitiesSpeakTheClientContract(t *testing.T) {
	executor := newDecisionExecutor(t)
	client := application.Actor{Type: "automation_client", ID: "client-a"}
	channel := application.Actor{Type: "automation_client", ID: "client-channel"}
	created, err := runDecisionCommand(t, executor, "decisions.create", `{
		"agent":"assistant","front":"Casa","question":"Aprovo o orçamento B?",
		"context":"Três orçamentos recebidos; B é 12% mais caro mas inclui impermeabilização.",
		"kind":"escolha","options":[{"label":"A","consequence":"mais barato"},{"label":"B"}],
		"recommended":2,"urgency":"hoje","effort":"rapido","deadline":"2026-12-31T18:00:00-03:00",
		"blocked":"agenda do pedreiro","origin_ref":"ain:example-1","dedupe_key":"reforma","read_minutes":3}`, client)
	if err != nil {
		t.Fatal(err)
	}
	result := created.(*application.DecisionCreateResult)
	card := result.Card
	if card.Owner.Type != "automation_client" || card.Owner.ID != "client-a" || card.Owner.Agent != "assistant" {
		t.Fatalf("owner = %+v", card.Owner)
	}
	if card.Recommended != "2" || card.Blocks != "agenda do pedreiro" || card.DueAt == nil || card.DueAt.Hour() != 21 {
		t.Fatalf("card = %+v", card)
	}
	again, err := runDecisionCommand(t, executor, "decisions.create", `{"question":"Aprovo o orçamento B?",
		"context":"Três orçamentos recebidos; B é 12% mais caro mas inclui impermeabilização.","kind":"aberta",
		"urgency":"hoje","effort":"rapido","dedupe_key":"reforma"}`, client)
	if err != nil || again.(*application.DecisionCreateResult).Created {
		t.Fatalf("dedupe create = %+v, %v", again, err)
	}
	mine, err := runDecisionCommand(t, executor, "decisions.list", `{"agent":"assistant"}`, client)
	if err != nil || len(mine.(map[string]any)["cards"].([]application.DecisionCardView)) != 1 {
		t.Fatalf("list mine = %+v, %v", mine, err)
	}
	others, _ := runDecisionCommand(t, executor, "decisions.list", `{}`, channel)
	if len(others.(map[string]any)["cards"].([]application.DecisionCardView)) != 0 {
		t.Fatalf("another client sees cards it does not own without all_owners")
	}
	all, _ := runDecisionCommand(t, executor, "decisions.list", `{"all_owners":true}`, channel)
	if len(all.(map[string]any)["cards"].([]application.DecisionCardView)) != 1 {
		t.Fatalf("supervision listing misses the card")
	}
	if _, err := runDecisionCommand(t, executor, "decisions.update", `{"ref":"D-1","urgency":"agora","deadline":""}`, client); err != nil {
		t.Fatalf("update now with blocked work: %v", err)
	}
	if _, err := runDecisionCommand(t, executor, "decisions.cancel", `{"ref":"D-1","reason":"x"}`, channel); err == nil {
		t.Fatal("a client that does not own the card cancelled it")
	}
	desk, err := runDecisionCommand(t, executor, "decisions.desk", `{}`, channel)
	if err != nil || desk.(*application.DecisionDeskView).Card == nil {
		t.Fatalf("urgent card is not on the desk: %+v, %v", desk, err)
	}
	answered, err := runDecisionCommand(t, executor, "decisions.answer", `{"option":"2","text":"pode","channel":"whatsapp","from_audio":true}`, channel)
	if err != nil || answered.(*application.DecisionCardView).Answers[0].OptionLabel != "B" {
		t.Fatalf("answer = %+v, %v", answered, err)
	}
	if _, err := runDecisionCommand(t, executor, "decisions.answer", `{"ref":"D-1","text":"de novo"}`, channel); application.ErrorCode(err) != "decision_already_answered" {
		t.Fatalf("second answer err = %v", err)
	}
	if _, err := runDecisionCommand(t, executor, "decisions.create", `{"question":"Q","context":"x","kind":"choice","urgency":"hoje","effort":"rapido","unknown":1}`, client); err == nil {
		t.Fatal("unknown payload field accepted")
	}
	if _, err := runDecisionCommand(t, executor, "decisions.create", `{"question":"Q","context":"Contexto com quarenta caracteres ou mais, certamente.","kind":"aberta","urgency":"hoje","effort":"rapido","deadline":"amanhã"}`, client); err == nil {
		t.Fatal("deadline without ISO format accepted")
	}
}

func TestDecisionCapabilitiesAreDescribed(t *testing.T) {
	definitions := decisionCollaborationDefinitions()
	if len(definitions) != 14 {
		t.Fatalf("definitions = %d", len(definitions))
	}
	scopes := map[string]string{}
	for _, definition := range definitions {
		if definition.Payload == nil && definition.Name != "decisions.desk" {
			t.Errorf("%s has no payload schema", definition.Name)
		}
		scopes[string(definition.Name)] = string(definition.Scopes[0])
		if definition.Payload != nil && len(definition.Payload.Example) > 0 && !json.Valid(definition.Payload.Example) {
			t.Errorf("%s example is not JSON", definition.Name)
		}
	}
	if scopes["decisions.create"] != "decisions:write" || scopes["decisions.answer"] != "decisions:answer" || scopes["decisions.list"] != "decisions:read" {
		t.Fatalf("scopes = %v", scopes)
	}
	for _, field := range definitions[0].Payload.Fields {
		if field.Description == "" {
			t.Errorf("decisions.create field %s has no description", field.Name)
		}
		if field.Name == "question" && !field.Required {
			t.Error("question must be required")
		}
	}
	if _, ok := knownScopes[ScopeDecisionsAnswer]; !ok || !strings.HasPrefix(string(ScopeDecisionsAnswer), "decisions:") {
		t.Fatal("decisions:answer is not a known scope")
	}
}

func TestDecisionContextRequestCapabilities(t *testing.T) {
	executor := newDecisionExecutor(t)
	client := application.Actor{Type: "automation_client", ID: "client-a"}
	channel := application.Actor{Type: "automation_client", ID: "client-channel"}
	for _, key := range []string{"billing", "region"} {
		if _, err := runDecisionCommand(t, executor, "decisions.create", `{"agent":"assistant","question":"Qual conta de faturamento?",
			"context":"O projeto GCP precisa de uma conta de faturamento antes do deploy de amanhã.","kind":"aberta",
			"urgency":"hoje","effort":"rapido","dedupe_key":"`+key+`"}`, client); err != nil {
			t.Fatal(err)
		}
	}
	requested, err := runDecisionCommand(t, executor, "decisions.request_context", `{"ref":"D-1","text":"me manda o link do console","channel":"whatsapp","from_audio":true}`, channel)
	if err != nil {
		t.Fatal(err)
	}
	card := requested.(*application.DecisionCardView)
	if card.Status != "snoozed" || !card.AwaitingContext || card.ContextRequest.Channel != "whatsapp" || card.ContextRequest.Delivery != "event_only" {
		t.Fatalf("requested = %+v %+v", card, card.ContextRequest)
	}
	if _, err := runDecisionCommand(t, executor, "decisions.update", `{"ref":"D-1","received":true}`, channel); err == nil {
		t.Fatal("a client that does not own the card acknowledged it")
	}
	acked, err := runDecisionCommand(t, executor, "decisions.update", `{"ref":"D-1","received":true}`, client)
	if err != nil || acked.(*application.DecisionCardView).ContextRequest.ReceivedAt == nil {
		t.Fatalf("received = %+v %v", acked, err)
	}
	back, err := runDecisionCommand(t, executor, "decisions.update", `{"ref":"D-1","link":"https://console.example.com/billing","context_reply":"Crie a conta e me passe o ID."}`, client)
	if err != nil {
		t.Fatal(err)
	}
	if card := back.(*application.DecisionCardView); card.Status != "queued" || card.Link != "https://console.example.com/billing" || card.ContextRequest.ReturnReason != "updated" {
		t.Fatalf("back = %+v", card)
	}
	if _, err := runDecisionCommand(t, executor, "decisions.next", `{"deck":"all"}`, channel); err != nil {
		t.Fatal(err)
	}
	skipped, err := runDecisionCommand(t, executor, "decisions.skip", `{"via":"whatsapp"}`, channel)
	if err != nil {
		t.Fatal(err)
	}
	result := skipped.(*application.DecisionSkipResult)
	if result.Skipped.Ref != "D-1" || result.Desk.Card == nil || result.Desk.Card.Ref != "D-2" {
		t.Fatalf("skip = %+v / %+v", result.Skipped, result.Desk.Card)
	}
	marked, err := runDecisionCommand(t, executor, "decisions.mark", `{"ref":"D-2","important":true}`, channel)
	if err != nil || !marked.(*application.DecisionCardView).Important {
		t.Fatalf("mark = %+v %v", marked, err)
	}
	listed, err := runDecisionCommand(t, executor, "decisions.list", `{"all_owners":true,"deck":"important"}`, channel)
	if err != nil || len(listed.(map[string]any)["cards"].([]application.DecisionCardView)) != 1 {
		t.Fatalf("important deck = %+v %v", listed, err)
	}
}

// The client's platform names the agent and gives an origin line; a name a
// person edited in OpenPoet stays.
func TestDecisionCreateTakesTheAgentNameAndOriginLabel(t *testing.T) {
	db, err := database.New(filepath.Join(t.TempDir(), "decisions.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	executor := &decisionCollaborationExecutor{service: application.NewDecisionService(db, nil)}
	client := application.Actor{Type: "automation_client", ID: "client-a"}
	created, err := runDecisionCommand(t, executor, "decisions.create", `{
		"agent":"joao","agent_name":"João","origin_label":"Task: revisar contratos","question":"Renovo o contrato?",
		"context":"O contrato vence no dia 20 e o reajuste proposto é de 4%, abaixo da inflação.",
		"kind":"sim_nao","urgency":"semana","effort":"rapido"}`, client)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if name, _ := db.DecisionAgentDisplayName(ctx, "client-a", "joao"); name != "João" {
		t.Fatalf("agent name = %q", name)
	}
	origin, _ := db.GetDecisionCardOrigin(ctx, created.(*application.DecisionCreateResult).Card.ID)
	if origin.Label != "Task: revisar contratos" {
		t.Fatalf("origin label = %q", origin.Label)
	}
	if err := db.SetDecisionAgentName(ctx, "client-a", "joao", "João Pedro"); err != nil {
		t.Fatal(err)
	}
	if _, err := runDecisionCommand(t, executor, "decisions.create", `{
		"agent":"joao","agent_name":"Joao","question":"E o aluguel?",
		"context":"O aluguel também vence no dia 20 e o proprietário pediu resposta até sexta.",
		"kind":"sim_nao","urgency":"semana","effort":"rapido"}`, client); err != nil {
		t.Fatal(err)
	}
	if name, _ := db.DecisionAgentDisplayName(ctx, "client-a", "joao"); name != "João Pedro" {
		t.Fatalf("an announced name replaced the edited one: %q", name)
	}
	if _, err := runDecisionCommand(t, executor, "decisions.create", `{"agent":"joao","origin_label":"`+strings.Repeat("x", 121)+`",
		"question":"Longo?","context":"Um rótulo de origem longo demais deve ser recusado pelo OpenPoet.","kind":"sim_nao","urgency":"semana","effort":"rapido"}`, client); err == nil {
		t.Fatal("a 121-character origin label was accepted")
	}
}
