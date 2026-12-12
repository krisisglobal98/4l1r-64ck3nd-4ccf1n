// Package access answers who is calling and whether they may act: may(user, menu, action), the rule of
// ALIR docs/auth-api.md. The caller comes from the access token of the Authentication service (jwt.go); in
// development, a default user with full access may stand in (DefaultUser).
package access

import (
	"context"
	"net/http"
	"strings"

	"alir.local/acct-service/internal/platform/apperr"
)

type User struct {
	// ID is the user's id in the Authentication service (UUID); audit columns store it.
	ID string
	// TenantID is the company the request acts in (claim tid); Row-Level Security keeps it to that tenant.
	TenantID string
	Username string
	// Name is the user's display name (claim name), for records that show who did something.
	Name string
	// Grants by menu (e.g. "acct.journal" → read, create, …); ignored when Full.
	Grants map[string][]string
	Full   bool
	// OrgScope is the deepest unit code of the account's organisation scope (claim ou; "" = the whole company): the books
	// of a legal entity are seen by users whose scope is its company unit, a unit above it, or a unit inside it.
	OrgScope string
}

type ctxKey struct{}

func WithUser(ctx context.Context, u User) context.Context {
	return context.WithValue(ctx, ctxKey{}, u)
}

func UserFrom(ctx context.Context) (User, bool) {
	u, ok := ctx.Value(ctxKey{}).(User)
	return u, ok
}

// Can reports whether u may do action on menu.
func Can(u User, menu, action string) bool {
	if u.Full {
		return true
	}
	for _, a := range u.Grants[menu] {
		if a == action {
			return true
		}
	}
	return false
}

// Require returns the signed-in user: 401 when there is none, 403 when they lack the action.
func Require(ctx context.Context, menu, action string) (User, error) {
	u, ok := UserFrom(ctx)
	if !ok {
		return User{}, &apperr.Error{Status: http.StatusUnauthorized, Code: "SIGNED_OUT", Message: "Sesi tidak ditemukan. Silakan masuk kembali."}
	}
	if !Can(u, menu, action) {
		return User{}, apperr.Forbidden()
	}
	return u, nil
}

// DefaultUser makes every request act as user id/username with full access (ACCT_AUTH_MODE=default-user:
// development and the e2e suite only, never production).
// The tenant is tenantID, or the X-Tenant-ID header of the request (the e2e suite checks the isolation with it).
func DefaultUser(id, username, tenantID string) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			u := User{ID: id, Username: username, Full: true, TenantID: tenantID}
			if h := r.Header.Get("X-Tenant-ID"); uuidLike(h) {
				u.TenantID = h
			}
			// The e2e suite acts as other people (maker and checker of one journal) with X-User-ID / X-User-Name, and
			// narrows the rights with X-Act-Grants "<menu>=<action>,…;<menu>=…" (it only narrows: this mode gives all).
			if h := r.Header.Get("X-User-ID"); uuidLike(h) {
				u.ID, u.Username = h, "user-"+h[len(h)-4:]
			}
			u.OrgScope = r.Header.Get("X-Org-Scope")
			if h := r.Header.Get("X-User-Name"); h != "" {
				u.Name = h
			}
			if h := r.Header.Get("X-Act-Grants"); h != "" {
				u.Full, u.Grants = false, map[string][]string{}
				for _, g := range strings.Split(h, ";") {
					if menu, acts, ok := strings.Cut(g, "="); ok {
						u.Grants[menu] = strings.Split(acts, ",")
					}
				}
			}
			next.ServeHTTP(w, r.WithContext(WithUser(r.Context(), u)))
		})
	}
}

// TenantOf is the tenant of the request's caller ("" when there is none).
func TenantOf(r *http.Request) string {
	u, _ := UserFrom(r.Context())
	return u.TenantID
}

// ActorOf is the caller's id and display name (else username) for the request; "" when signed out.
func ActorOf(r *http.Request) (string, string) {
	u, ok := UserFrom(r.Context())
	if !ok {
		return "", ""
	}
	if n := strings.TrimSpace(u.Name); n != "" {
		return u.ID, n
	}
	return u.ID, u.Username
}
