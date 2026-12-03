//go:build integration

package app_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/lestrrat-go/jwx/v3/jwa"
	"github.com/lestrrat-go/jwx/v3/jwk"
	"github.com/lestrrat-go/jwx/v3/jwt"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/identity/app"
	"github.com/Fredrick-Kairu/vaspro-v4/tools/fakes/tenantaccess"
)

// The explorer's token (task 8.3, OQ-40): a signed-in user gets a token
// for one of the account's sandbox clients, without its secret. It's the
// client's token, lasting an hour, naming the session and the user so
// the gateway can end it with the session.
func TestExplorerToken(t *testing.T) {
	ctx := context.Background()
	svc, _, sender, clk, _ := newTestService(t)
	if err := svc.EnsureActiveSigningKey(ctx); err != nil {
		t.Fatal(err)
	}
	user := signedInUserID(t, ctx, svc, sender, "explorer@example.com")
	tenant := tenantOf(user)
	session := uuid.New()
	sandbox, err := svc.CreateApiClient(ctx, tenant, user, "explorer", "sandbox", []string{"sms:send", "sms:read"}, nil, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}

	tok, err := svc.ExplorerToken(ctx, user, session, tenant, sandbox.ID, "")
	if err != nil {
		t.Fatal(err)
	}
	if tok.TokenType != "Bearer" || tok.ExpiresIn != 3600 || tok.Scope != "sms:send sms:read" {
		t.Fatalf("token %+v", tok)
	}
	keys, err := svc.PublishableSigningKeys(ctx)
	if err != nil {
		t.Fatal(err)
	}
	pub, err := jwk.Import(keys[0].PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := jwt.Parse([]byte(tok.AccessToken), jwt.WithKey(jwa.EdDSA(), pub), jwt.WithClock(jwt.ClockFunc(clk.Now)))
	if err != nil {
		t.Fatalf("the token doesn't verify against the published keys: %v", err)
	}
	claim := func(name string) string {
		var v string
		if err := parsed.Get(name, &v); err != nil {
			t.Fatalf("claim %s: %v", name, err)
		}
		return v
	}
	if claim("client_id") != sandbox.ID.String() || claim("tid") != tenant.String() || claim("env") != "sandbox" ||
		claim("sid") != session.String() || claim("uid") != user.String() || claim("via") != "explorer" {
		t.Fatalf("claims client %s tid %s env %s sid %s uid %s via %s", claim("client_id"), claim("tid"), claim("env"), claim("sid"), claim("uid"), claim("via"))
	}
	if exp, ok := parsed.Expiration(); !ok || !exp.Equal(clk.Now().Add(time.Hour).Truncate(time.Second)) {
		t.Fatalf("expires %v", exp)
	}

	t.Run("fewer scopes when asked", func(t *testing.T) {
		tok, err := svc.ExplorerToken(ctx, user, session, tenant, sandbox.ID, "sms:read")
		if err != nil || tok.Scope != "sms:read" {
			t.Fatalf("%+v %v", tok, err)
		}
		if _, err := svc.ExplorerToken(ctx, user, session, tenant, sandbox.ID, "payments:topup"); !errors.Is(err, app.ErrValidation) {
			t.Fatalf("a scope the client hasn't: %v", err)
		}
	})
	t.Run("never a live client", func(t *testing.T) {
		live, err := svc.CreateApiClient(ctx, tenant, user, "live", "live", []string{"sms:send"}, nil, nil, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := svc.ExplorerToken(ctx, user, session, tenant, live.ID, ""); !errors.Is(err, app.ErrNotSandbox) {
			t.Fatalf("a live client: %v", err)
		}
	})
	t.Run("only the account's own, active clients", func(t *testing.T) {
		other := tenantOf(uuid.New())
		if _, err := svc.ExplorerToken(ctx, user, session, other, sandbox.ID, ""); !errors.Is(err, app.ErrNotFound) {
			t.Fatalf("from another account: %v", err)
		}
		if _, err := svc.ExplorerToken(ctx, user, session, tenant, uuid.New(), ""); !errors.Is(err, app.ErrNotFound) {
			t.Fatalf("an unknown client: %v", err)
		}
		revoked, err := svc.CreateApiClient(ctx, tenant, user, "revoked", "sandbox", []string{"sms:send"}, nil, nil, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := svc.RevokeApiClient(ctx, tenant, user, revoked.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := svc.ExplorerToken(ctx, user, session, tenant, revoked.ID, ""); !errors.Is(err, app.ErrNotFound) {
			t.Fatalf("a revoked client: %v", err)
		}
		soon := clk.Now().Add(time.Minute)
		expiring, err := svc.CreateApiClient(ctx, tenant, user, "expiring", "sandbox", []string{"sms:send"}, nil, &soon, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		clk.Advance(2 * time.Minute)
		if _, err := svc.ExplorerToken(ctx, user, session, tenant, expiring.ID, ""); !errors.Is(err, app.ErrNotFound) {
			t.Fatalf("an expired client: %v", err)
		}
	})
}

// TestExplorerSessionValid: what the gateway asks on every explorer call.
// The token's session must be the user's own, still signed in, and the
// user must still have credentials:read in the account.
func TestExplorerSessionValid(t *testing.T) {
	ctx := context.Background()
	access := &tenantaccess.Fake{}
	svc, _, sender, _, _ := newTestServiceWith(t, nil, access)
	setPassword(t, ctx, svc, sender, "ada@example.com", "a-strong-password")
	signedIn, err := svc.SignIn(ctx, "ada@example.com", "a-strong-password", nil, "test-agent")
	if err != nil {
		t.Fatal(err)
	}
	session, user, err := svc.ResolveSession(ctx, signedIn.Session.Token)
	if err != nil {
		t.Fatal(err)
	}
	tenant := uuid.New()
	access.GrantOnly(user, tenant, "credentials:read")
	valid := func() bool {
		t.Helper()
		ok, err := svc.ExplorerSessionValid(ctx, user, session, tenant)
		if err != nil {
			t.Fatal(err)
		}
		return ok
	}
	if !valid() {
		t.Fatal("a signed-in member's session isn't valid")
	}
	other := uuid.New()
	access.GrantOnly(other, tenant, "credentials:read") // a member too: only the session's owner differs
	if ok, _ := svc.ExplorerSessionValid(ctx, other, session, tenant); ok {
		t.Fatal("valid for another user")
	}
	if ok, _ := svc.ExplorerSessionValid(ctx, user, uuid.New(), tenant); ok {
		t.Fatal("valid for an unknown session")
	}
	access.GrantOnly(user, tenant, "account:read")
	if valid() {
		t.Fatal("valid without credentials:read")
	}
	access.GrantOnly(user, tenant, "credentials:read")
	access.Revoke(user, tenant)
	if valid() {
		t.Fatal("valid after the member was removed")
	}
	access.GrantOnly(user, tenant, "credentials:read")
	if err := svc.RevokeSession(ctx, user, session); err != nil {
		t.Fatal(err)
	}
	if valid() {
		t.Fatal("valid after signing out")
	}
}
