package handlers

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"openpoet/internal/application"
)

func dqTestRouter(t *testing.T) (*API, http.Handler) {
	t.Helper()
	api, services := platformCompositionFixture(t)
	if err := api.ConfigurePlatformServices(services); err != nil {
		t.Fatal(err)
	}
	router := chi.NewRouter()
	router.Route("/api", func(r chi.Router) {
		r.Post("/decisions", api.CreateDecision)
		r.Post("/dq/pair-codes", api.CreateDQPairCode)
		r.Post("/dq/pair-requests/approve", api.ApproveDQPairRequest)
		r.Get("/dq/devices", api.ListDQDevices)
	})
	api.RegisterDQRoutes(router)
	return api, router
}

func dqRequest(t *testing.T, router http.Handler, method, path, credential string, body any) (*httptest.ResponseRecorder, map[string]any) {
	t.Helper()
	var reader *bytes.Reader
	if body != nil {
		encoded, _ := json.Marshal(body)
		reader = bytes.NewReader(encoded)
	} else {
		reader = bytes.NewReader(nil)
	}
	request := httptest.NewRequest(method, path, reader)
	if credential != "" {
		request.Header.Set("Authorization", "Bearer "+credential)
	}
	recorder := httptest.NewRecorder()
	router.ServeHTTP(recorder, request)
	decoded := map[string]any{}
	_ = json.Unmarshal(recorder.Body.Bytes(), &decoded)
	return recorder, decoded
}

func dqPair(t *testing.T, router http.Handler, person *application.Actor) string {
	t.Helper()
	minted, code := artifactRequest(t, router, http.MethodPost, "/api/dq/pair-codes", nil, person)
	if minted.Code != http.StatusCreated {
		t.Fatalf("pair code = %d %s", minted.Code, minted.Body.String())
	}
	paired, body := dqRequest(t, router, http.MethodPost, "/dq/1/pair", "", map[string]any{"code": code["code"], "device_name": "S21"})
	if paired.Code != http.StatusCreated {
		t.Fatalf("pair = %d %s", paired.Code, paired.Body.String())
	}
	if again, _ := dqRequest(t, router, http.MethodPost, "/dq/1/pair", "", map[string]any{"code": code["code"], "device_name": "x"}); again.Code != http.StatusNotFound {
		t.Fatalf("a used code paired again: %d", again.Code)
	}
	return body["credential"].(string)
}

func TestDQPairListAnswerIdempotent(t *testing.T) {
	_, router := dqTestRouter(t)
	person := application.Actor{Type: "user", ID: platformUIActorID}
	session := application.Actor{Type: "session", ID: "sess-x"}

	if minted, _ := artifactRequest(t, router, http.MethodPost, "/api/dq/pair-codes", nil, &session); minted.Code != http.StatusForbidden {
		t.Fatalf("a session minted a pairing code: %d", minted.Code)
	}
	credential := dqPair(t, router, &person)

	created, body := artifactRequest(t, router, http.MethodPost, "/api/decisions", map[string]any{
		"question": "Which account?", "context": "Two billing accounts exist and only one has the billing role.",
		"kind": "choice", "options": []map[string]string{{"label": "018A34"}, {"label": "02B1"}}, "recommended": "1",
		"urgency": "today", "effort": "quick",
	}, &person)
	if created.Code != http.StatusCreated {
		t.Fatalf("create = %d %s", created.Code, created.Body.String())
	}
	id := body["card"].(map[string]any)["id"].(string)

	if unauth, _ := dqRequest(t, router, http.MethodGet, "/dq/1/cards", "", nil); unauth.Code != http.StatusUnauthorized {
		t.Fatalf("no credential = %d", unauth.Code)
	}
	listed, page := dqRequest(t, router, http.MethodGet, "/dq/1/cards", credential, nil)
	if listed.Code != http.StatusOK || len(page["cards"].([]any)) != 1 || page["cursor"] == "" {
		t.Fatalf("list = %d %v", listed.Code, page)
	}
	card := page["cards"].([]any)[0].(map[string]any)
	if card["status"] != "open" || card["options"].([]any)[0].(map[string]any)["recommended"] != true {
		t.Fatalf("card = %v", card)
	}

	// Free text on a choice card is text, never an option (the D-33 bug).
	answer := map[string]any{"op_id": "op-1", "text": "Neither", "from_audio": true}
	first, answered := dqRequest(t, router, http.MethodPost, "/dq/1/cards/"+id+"/answer", credential, answer)
	if first.Code != http.StatusOK || answered["status"] != "answered" {
		t.Fatalf("answer = %d %v", first.Code, answered)
	}
	got := answered["answer"].(map[string]any)
	if got["option_id"] != nil || got["text"] != "Neither" || got["from_audio"] != true || got["channel"] != "app" {
		t.Fatalf("answer recorded as %v", got)
	}
	// The same op_id returns the same result; a new op_id is refused.
	replay, replayed := dqRequest(t, router, http.MethodPost, "/dq/1/cards/"+id+"/answer", credential, answer)
	if replay.Code != http.StatusOK || replayed["version"] != answered["version"] {
		t.Fatalf("replay = %d %v", replay.Code, replayed)
	}
	second, refused := dqRequest(t, router, http.MethodPost, "/dq/1/cards/"+id+"/answer", credential, map[string]any{"op_id": "op-2", "option_id": "1"})
	if second.Code != http.StatusConflict || refused["error"].(map[string]any)["code"] != "already_answered" {
		t.Fatalf("second answer = %d %v", second.Code, refused)
	}
	reused, _ := dqRequest(t, router, http.MethodPost, "/dq/1/cards/"+id+"/skip", credential, map[string]any{"op_id": "op-1"})
	if reused.Code != http.StatusConflict {
		t.Fatalf("op_id reused for another action = %d", reused.Code)
	}

	// Changes after the cursor include the answered card.
	_, delta := dqRequest(t, router, http.MethodGet, "/dq/1/cards?since="+page["cursor"].(string), credential, nil)
	found := false
	for _, c := range delta["cards"].([]any) {
		if c.(map[string]any)["id"] == id && c.(map[string]any)["status"] == "answered" {
			found = true
		}
	}
	if !found {
		t.Fatalf("answered card missing after the cursor: %v", delta)
	}

	// Revoked credentials stop working.
	if gone, _ := dqRequest(t, router, http.MethodDelete, "/dq/1/device", credential, nil); gone.Code != http.StatusNoContent {
		t.Fatalf("unpair = %d", gone.Code)
	}
	if after, _ := dqRequest(t, router, http.MethodGet, "/dq/1/cards", credential, nil); after.Code != http.StatusUnauthorized {
		t.Fatalf("revoked credential = %d", after.Code)
	}
}

func TestDQCredentialIsNotARESTActor(t *testing.T) {
	api, _ := dqTestRouter(t)
	request := httptest.NewRequest(http.MethodPost, "/api/decisions", nil)
	request.Header.Set("Authorization", "Bearer "+dqCredentialPrefix+"anything")
	if _, ok := resolveRESTActor(api.db, []byte("secret"), nil, "", request); ok {
		t.Fatal("a dq credential resolved as a REST actor")
	}
}

func TestDQPairByCodeTheAppShows(t *testing.T) {
	_, router := dqTestRouter(t)
	person := application.Actor{Type: "user", ID: platformUIActorID}
	session := application.Actor{Type: "session", ID: "sess-x"}

	started, start := dqRequest(t, router, http.MethodPost, "/dq/1/pair/start", "", map[string]any{"device_name": "POCO X8 Pro", "platform": "android"})
	if started.Code != http.StatusCreated || start["device_code"] == "" || len(start["user_code"].(string)) != 9 {
		t.Fatalf("start = %d %v", started.Code, start)
	}
	deviceCode := start["device_code"].(string)
	userCode := start["user_code"].(string)

	if waiting, body := dqRequest(t, router, http.MethodPost, "/dq/1/pair/poll", "", map[string]any{"device_code": deviceCode}); waiting.Code != http.StatusAccepted || body["status"] != "pending" {
		t.Fatalf("poll before approval = %d %v", waiting.Code, body)
	}
	if denied, _ := artifactRequest(t, router, http.MethodPost, "/api/dq/pair-requests/approve", map[string]any{"user_code": userCode}, &session); denied.Code != http.StatusForbidden {
		t.Fatalf("a session approved a pairing: %d", denied.Code)
	}
	if wrong, _ := artifactRequest(t, router, http.MethodPost, "/api/dq/pair-requests/approve", map[string]any{"user_code": "AAAA-AAAA"}, &person); wrong.Code != http.StatusNotFound {
		t.Fatalf("an unknown code was approved: %d", wrong.Code)
	}
	// Case and dashes do not matter.
	typed := strings.ToLower(strings.ReplaceAll(userCode, "-", ""))
	approved, body := artifactRequest(t, router, http.MethodPost, "/api/dq/pair-requests/approve", map[string]any{"user_code": typed}, &person)
	if approved.Code != http.StatusOK || body["device_name"] != "POCO X8 Pro" {
		t.Fatalf("approve = %d %v", approved.Code, body)
	}

	paired, result := dqRequest(t, router, http.MethodPost, "/dq/1/pair/poll", "", map[string]any{"device_code": deviceCode})
	if paired.Code != http.StatusCreated {
		t.Fatalf("poll after approval = %d %v", paired.Code, result)
	}
	credential := result["credential"].(string)
	if listed, _ := dqRequest(t, router, http.MethodGet, "/dq/1/cards", credential, nil); listed.Code != http.StatusOK {
		t.Fatalf("the delivered credential does not work: %d", listed.Code)
	}
	if again, _ := dqRequest(t, router, http.MethodPost, "/dq/1/pair/poll", "", map[string]any{"device_code": deviceCode}); again.Code != http.StatusGone {
		t.Fatalf("the credential was delivered twice: %d", again.Code)
	}
	if again, _ := artifactRequest(t, router, http.MethodPost, "/api/dq/pair-requests/approve", map[string]any{"user_code": userCode}, &person); again.Code != http.StatusNotFound {
		t.Fatalf("a delivered code was approved again: %d", again.Code)
	}
	if unknown, _ := dqRequest(t, router, http.MethodPost, "/dq/1/pair/poll", "", map[string]any{"device_code": "nope"}); unknown.Code != http.StatusNotFound {
		t.Fatalf("unknown device code = %d", unknown.Code)
	}
	listedDevices, devices := artifactRequest(t, router, http.MethodGet, "/api/dq/devices", nil, &person)
	if listedDevices.Code != http.StatusOK || devices["devices"].([]any)[0].(map[string]any)["name"] != "POCO X8 Pro" {
		t.Fatalf("devices = %d %v", listedDevices.Code, devices)
	}

	// Requests nobody approves are capped.
	for i := 0; i < dqPairWaitingLimit; i++ {
		dqRequest(t, router, http.MethodPost, "/dq/1/pair/start", "", map[string]any{"device_name": "x"})
	}
	if capped, _ := dqRequest(t, router, http.MethodPost, "/dq/1/pair/start", "", map[string]any{"device_name": "x"}); capped.Code != http.StatusTooManyRequests {
		t.Fatalf("waiting requests are not capped: %d", capped.Code)
	}
}
