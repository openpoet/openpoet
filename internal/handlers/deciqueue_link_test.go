package handlers

import (
	"context"
	"testing"

	"openpoet/internal/application"
)

// The phone opens a card's link as an absolute http(s) URL, or there is no
// link. A link stored absolute (as myLifeOS agents send, D-393) used to reach
// the app empty, so "Abrir: documento" opened nothing.
func TestDeciQueueLinkIsAlwaysOpenable(t *testing.T) {
	t.Setenv(application.PublicBaseURLEnv, "https://openpoet.example.com")
	api, _ := deciqueueTestRouter(t)
	ctx := context.Background()
	card := func(link, artifact string) application.DecisionCardView {
		return application.DecisionCardView{Ref: "D-1", Kind: "read", Link: link, ArtifactID: artifact, ReadMinutes: 20}
	}
	cases := []struct {
		name, link, artifact, url, artifactOf string
		protected                             bool
	}{
		{"absolute external", "https://docs.example.org/plan?x=1", "", "https://docs.example.org/plan?x=1", "", false},
		{"absolute artifact on this OpenPoet (D-393)", "https://openpoet.example.com/app/artifact/2331b3c7", "", "https://openpoet.example.com/app/artifact/2331b3c7", "2331b3c7", true},
		{"artifact on another host stays external", "https://other.example.net/app/artifact/2331b3c7", "", "https://other.example.net/app/artifact/2331b3c7", "", false},
		{"relative OpenPoet path", "/app/doc/42", "", "https://openpoet.example.com/app/doc/42", "", false},
		{"relative artifact path", "/app/artifact/abcd1234", "", "https://openpoet.example.com/app/artifact/abcd1234", "abcd1234", true},
		{"artifact_id", "", "abcd1234", "https://openpoet.example.com/app/artifact/abcd1234", "abcd1234", true},
	}
	for _, c := range cases {
		view := card(c.link, c.artifact)
		got := api.deciqueueLinkOf(ctx, view)
		if got == nil || got.URL != c.url || got.Protected != c.protected || got.ReadMinutes != 20 {
			t.Errorf("%s: link = %+v, want url %q protected %v", c.name, got, c.url, c.protected)
		}
		if id := api.deciqueueArtifactOf(ctx, view); id != c.artifactOf {
			t.Errorf("%s: artifact = %q, want %q", c.name, id, c.artifactOf)
		}
	}
	for _, bad := range []string{"javascript:alert(1)", "ftp://example.org/x", "not a url"} {
		if got := api.deciqueueLinkOf(ctx, card(bad, "")); got != nil {
			t.Errorf("%q: a link the phone cannot open was sent: %+v", bad, got)
		}
	}
}

// Without a public base URL a path cannot be opened on the phone, but an
// absolute link still can.
func TestDeciQueueLinkWithoutPublicBase(t *testing.T) {
	t.Setenv(application.PublicBaseURLEnv, "")
	api, _ := deciqueueTestRouter(t)
	ctx := context.Background()
	if got := api.deciqueueLinkOf(ctx, application.DecisionCardView{Link: "/app/doc/1"}); got != nil {
		t.Fatalf("a bare path was sent: %+v", got)
	}
	got := api.deciqueueLinkOf(ctx, application.DecisionCardView{Link: "https://docs.example.org/a"})
	if got == nil || got.URL != "https://docs.example.org/a" {
		t.Fatalf("an absolute link was dropped: %+v", got)
	}
}
