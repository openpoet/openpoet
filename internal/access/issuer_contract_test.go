package access

import (
	"context"
	"testing"
)

// An adapter implementing only Refresh must be impossible to install.
type undeclaredIssuer struct{}

func (undeclaredIssuer) Refresh(context.Context, RefreshSpec) (RefreshResult, error) {
	return RefreshResult{}, ErrUnavailable
}
func TestIssuerMustDeclareInvalidation(t *testing.T) {
	if _, ok := any(undeclaredIssuer{}).(Refresher); ok {
		t.Fatal("undeclared issuer satisfies connector contract")
	}
}
