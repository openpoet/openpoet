// Package agyterms recognises Google's answer when Antigravity is suspended
// on an account for a Terms of Service violation, and words what OpenPoet
// tells the user instead.
//
// agy 1.5.25 reports the suspension in the turn itself: the language server
// logs "transport error (PermissionDenied, HTTP 403): This service has been
// disabled in this account for violation of Terms of Service. Please submit
// an appeal to continue using this product." and the client receives the
// same sentence as assistant text, followed by "Submit Appeal: <AppealURL>"
// and a normal end_turn. Google's API names the reason TOS_VIOLATION.
package agyterms

import "strings"

const (
	// AppealURL is the appeal page agy itself prints with the suspension.
	AppealURL = "https://antigravity.google.com/appeal"
	// TermsURL holds the Antigravity Additional Terms of Service.
	TermsURL = "https://antigravity.google/terms"
)

// IsSuspension reports whether text carries Antigravity's account-suspension
// answer.
func IsSuspension(text string) bool {
	lower := strings.ToLower(text)
	if strings.Contains(lower, "tos_violation") {
		return true
	}
	return strings.Contains(lower, "violation of terms of service") &&
		(strings.Contains(lower, "disabled") || strings.Contains(lower, "suspend") || strings.Contains(lower, "appeal"))
}

// Message is what a session shows once the suspension is detected.
func Message() string {
	return "Google suspended Antigravity on this account for a Terms of Service violation (TOS_VIOLATION). " +
		"OpenPoet will not send this session any more prompts: every new request counts against the account, " +
		"and Google bans an account permanently on a second violation. Appeal at " + AppealURL +
		" and wait for the answer before using Antigravity again."
}
