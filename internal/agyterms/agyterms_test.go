package agyterms

import (
	"strings"
	"testing"
)

func TestIsSuspension(t *testing.T) {
	for _, text := range []string{
		// agy 1.5.25, assistant text of the first prompt on a suspended account.
		"\n⚠ This service has been disabled in this account for violation of Terms of Service. Please submit an appeal to continue using this product.\n\nSubmit Appeal: https://antigravity.google.com/appeal\n",
		// The same answer as the language server logs it.
		"generating and executing: transport error (PermissionDenied, HTTP 403): This service has been disabled in this account for violation of Terms of Service. Please submit an appeal to continue using this product.:",
		`{"error":{"code":403,"status":"PERMISSION_DENIED","details":[{"reason":"TOS_VIOLATION"}]}}`,
	} {
		if !IsSuspension(text) {
			t.Errorf("not recognised: %q", text)
		}
	}
	for _, text := range []string{
		"",
		"Here is a summary of the Terms of Service you asked about.",
		"HTTP 403: permission denied for bucket",
		"You are not logged into Antigravity.",
	} {
		if IsSuspension(text) {
			t.Errorf("false positive: %q", text)
		}
	}
}

func TestMessageNamesTheAppeal(t *testing.T) {
	if msg := Message(); !strings.Contains(msg, AppealURL) || !strings.Contains(msg, "TOS_VIOLATION") {
		t.Fatalf("message = %q", msg)
	}
}
