package httpapi

import (
	"context"
	"net/http"
	"strconv"
	"time"

	"github.com/gochathub/gochathub-server/internal/service"
)

// --- admin: /admin/users, /admin/audit (docs/ADMIN_USERS_DESIGN.md) ---

type reauthBody struct {
	Password    string `json:"password"`
	Code        string `json:"code"`
	NewPassword string `json:"new_password"`
	Role        string `json:"role"`
}

func (b reauthBody) ra() service.Reauth { return service.Reauth{Password: b.Password, Code: b.Code} }

// reauthGuard: destructive routes verify the admin's password, so they share
// the login brute-force bucket.
func (a *API) reauthGuard(w http.ResponseWriter, r *http.Request) bool {
	return a.signupGuard(w, r)
}

func (a *API) handleAdminListUsers(w http.ResponseWriter, r *http.Request) {
	p, _ := principalFrom(r.Context())
	q := r.URL.Query()
	limit, _ := strconv.Atoi(q.Get("limit"))
	offset, _ := strconv.Atoi(q.Get("offset"))
	out, err := a.svc.AdminUsers.List(r.Context(), p, q.Get("q"), limit, offset)
	if err != nil {
		a.mapError(w, err)
		return
	}
	writeJSON(w, 200, out)
}

func (a *API) handleAdminGetUser(w http.ResponseWriter, r *http.Request) {
	p, _ := principalFrom(r.Context())
	out, err := a.svc.AdminUsers.Get(r.Context(), p, r.PathValue("userId"))
	if err != nil {
		a.mapError(w, err)
		return
	}
	writeJSON(w, 200, out)
}

func (a *API) handleAdminPatchUser(w http.ResponseWriter, r *http.Request) {
	p, _ := principalFrom(r.Context())
	var in struct {
		Enabled *bool `json:"enabled"`
	}
	if err := decodeJSON(r, &in); err != nil || in.Enabled == nil {
		writeError(w, 400, "validation", "enabled is required")
		return
	}
	if err := a.svc.AdminUsers.SetEnabled(r.Context(), p, r.PathValue("userId"), *in.Enabled); err != nil {
		a.mapError(w, err)
		return
	}
	a.handleAdminGetUser(w, r)
}

func (a *API) handleAdminSetRole(w http.ResponseWriter, r *http.Request) {
	p, _ := principalFrom(r.Context())
	var in reauthBody
	if err := decodeJSON(r, &in); err != nil {
		writeError(w, 400, "validation", "bad body")
		return
	}
	if !a.reauthGuard(w, r) {
		return
	}
	out, err := a.svc.AdminUsers.SetRole(r.Context(), p, r.PathValue("userId"), in.Role, in.ra())
	if err != nil {
		a.mapError(w, err)
		return
	}
	writeJSON(w, 200, out)
}

// adminReauthRoute builds a 204 handler for the password-confirmed actions.
func (a *API) adminReauthRoute(do func(r *http.Request, p service.Principal, id string, in reauthBody) error) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		p, _ := principalFrom(r.Context())
		var in reauthBody
		if err := decodeJSON(r, &in); err != nil {
			writeError(w, 400, "validation", "bad body")
			return
		}
		if !a.reauthGuard(w, r) {
			return
		}
		if err := do(r, p, r.PathValue("userId"), in); err != nil {
			a.mapError(w, err)
			return
		}
		w.WriteHeader(204)
	}
}

func (a *API) handleAdminSetPassword() http.HandlerFunc {
	return a.adminReauthRoute(func(r *http.Request, p service.Principal, id string, in reauthBody) error {
		return a.svc.AdminUsers.SetPassword(r.Context(), p, id, in.NewPassword, in.ra())
	})
}

func (a *API) handleAdminResetTOTP() http.HandlerFunc {
	return a.adminReauthRoute(func(r *http.Request, p service.Principal, id string, in reauthBody) error {
		return a.svc.AdminUsers.ResetTOTP(r.Context(), p, id, in.ra())
	})
}

func (a *API) handleAdminDeleteUser() http.HandlerFunc {
	return a.adminReauthRoute(func(r *http.Request, p service.Principal, id string, in reauthBody) error {
		return a.svc.AdminUsers.Delete(r.Context(), p, id, in.ra())
	})
}

func (a *API) handleAdminResetPasskeys(w http.ResponseWriter, r *http.Request) {
	p, _ := principalFrom(r.Context())
	var in reauthBody
	if err := decodeJSON(r, &in); err != nil {
		writeError(w, 400, "validation", "bad body")
		return
	}
	if !a.reauthGuard(w, r) {
		return
	}
	n, err := a.svc.AdminUsers.ResetPasskeys(r.Context(), p, r.PathValue("userId"), in.ra())
	if err != nil {
		a.mapError(w, err)
		return
	}
	writeJSON(w, 200, map[string]int64{"removed": n})
}

func (a *API) handleAdminSetNotif(w http.ResponseWriter, r *http.Request) {
	p, _ := principalFrom(r.Context())
	var in struct {
		RoomID *string `json:"room_id"`
		Mode   string  `json:"mode"`
	}
	if err := decodeJSON(r, &in); err != nil {
		writeError(w, 400, "validation", "bad body")
		return
	}
	if err := a.svc.AdminUsers.SetNotifMode(r.Context(), p, r.PathValue("userId"), in.RoomID, in.Mode); err != nil {
		a.mapError(w, err)
		return
	}
	w.WriteHeader(204)
}

func (a *API) handleAdminDisableDigest(w http.ResponseWriter, r *http.Request) {
	p, _ := principalFrom(r.Context())
	if err := a.svc.AdminUsers.DisableDigest(r.Context(), p, r.PathValue("userId")); err != nil {
		a.mapError(w, err)
		return
	}
	w.WriteHeader(204)
}

func (a *API) handleAdminAudit(w http.ResponseWriter, r *http.Request) {
	p, _ := principalFrom(r.Context())
	q := r.URL.Query()
	var before *time.Time
	if v := q.Get("before"); v != "" {
		t, err := time.Parse(time.RFC3339Nano, v)
		if err != nil {
			writeError(w, 400, "validation", "before must be RFC 3339")
			return
		}
		before = &t
	}
	limit, _ := strconv.Atoi(q.Get("limit"))
	out, err := a.svc.AdminUsers.Audit(r.Context(), p, q.Get("action"), q.Get("actor"), q.Get("target"), before, q.Get("before_id"), limit)
	if err != nil {
		a.mapError(w, err)
		return
	}
	writeJSON(w, 200, out)
}

// adminOnly rejects non-admins and API tokens before any body is parsed.
func (a *API) adminOnly(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p, _ := principalFrom(r.Context())
		if err := a.svc.AdminUsers.Gate(p); err != nil {
			a.mapError(w, err)
			return
		}
		p.IP = ipForAudit(r, a.trustProxy)
		h.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), ctxPrincipal, p)))
	})
}
