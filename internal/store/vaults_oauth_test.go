package store

import (
	"context"
	"errors"
	"testing"

	"github.com/MiniMax-AI/OpenAgentCore/internal/contracts"
)

func TestRedirectURIAllowedAndSSRFIPEnforcement(t *testing.T) {
	// Empty allowlist must reject arbitrary redirect_uri values and only match registered/default URIs.
	if redirectURIAllowed("https://evil.example.com/cb", "", "", nil) {
		t.Fatalf("expected empty allowlist without default/reg to reject arbitrary redirect_uri")
	}
	if !redirectURIAllowed("https://app.example.com/oauth/callback", "", "https://app.example.com/oauth/callback", nil) {
		t.Fatalf("expected exact match against defaultRedirectURI when allowlist empty")
	}
	for _, traversal := range []string{
		"https://app.example.com/oauth/callback/../evil",
		"https://app.example.com/oauth/callback/%2e%2e/evil",
		"https://app.example.com/oauth/callback/%2E%2E/evil",
		"https://app.example.com/oauth/callback/%252e%252e/evil",
		`https://app.example.com/oauth/callback\..\evil`,
		"https://app.example.com/oauth/callback_evil",
	} {
		if redirectURIAllowed(traversal, "", "", []string{"https://app.example.com/oauth/callback"}) {
			t.Fatalf("expected traversal/mismatch %q rejected in redirect_uri", traversal)
		}
	}
	if !redirectURIAllowed("https://app.example.com/oauth/callback/sub", "", "", []string{"https://app.example.com/oauth/callback"}) {
		t.Fatalf("expected sub-path under allowlisted path accepted")
	}

	// Non-private SSRF check must block loopback and link-local metadata endpoints directly.
	ctx := context.Background()
	for _, blocked := range []string{"https://169.254.169.254/authorize", "https://127.0.0.1/authorize", "http://[::1]/authorize"} {
		if _, err := contracts.CheckOutboundHostSSRF(ctx, blocked, false, nil); !errors.Is(err, contracts.ErrSSRFBlocked) {
			t.Fatalf("expected ErrSSRFBlocked for %s, got %v", blocked, err)
		}
	}
}
