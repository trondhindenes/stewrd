package console

import (
	"slices"
	"strings"
	"testing"
)

// Every fixed top-level path the console serves must be a reserved org name, or an org with
// that name would lose its /{org} page.
func TestReservedOrgNamesCoverEveryConsoleRoute(t *testing.T) {
	c := &Console{sso: &ssoClient{}} // with SSO, so its routes are registered too
	mux := c.routes()
	if len(mux.patterns) < 10 {
		t.Fatalf("only %d routes recorded: %v", len(mux.patterns), mux.patterns)
	}
	for _, p := range mux.patterns {
		path := p
		if _, after, ok := strings.Cut(p, " "); ok { // drop the method
			path = after
		}
		first, _, _ := strings.Cut(strings.TrimPrefix(path, "/"), "/")
		if first == "" || strings.HasPrefix(first, "{") {
			continue // "/", "/{$}" and the /{org}/… routes themselves
		}
		if !slices.Contains(ReservedOrgNames, first) {
			t.Errorf("route %q: %q isn't in ReservedOrgNames", p, first)
		}
	}
}

func TestCheckOrgName(t *testing.T) {
	for _, ok := range []string{"acme", "default", "api-team", "settingsco"} {
		if err := CheckOrgName(ok); err != nil {
			t.Errorf("%q refused: %v", ok, err)
		}
	}
	for _, bad := range []string{"api", "settings", "Login", "cli-login", "healthz"} {
		err := CheckOrgName(bad)
		if err == nil {
			t.Errorf("%q accepted", bad)
		} else if !strings.Contains(err.Error(), "STEWRD_ORG") {
			t.Errorf("%q: the error doesn't say what to change: %v", bad, err)
		}
	}
}
