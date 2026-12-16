package httpapi

import "net/http"

func (a *API) handleGetEmailDigest(w http.ResponseWriter, r *http.Request) {
	p, _ := principalFrom(r.Context())
	v, err := a.svc.Digest.Get(r.Context(), p)
	if err != nil {
		a.mapError(w, err)
		return
	}
	writeJSON(w, 200, v)
}

// handleSetEmailDigest: body {"delay_minutes": 15} turns it on, null turns it off.
func (a *API) handleSetEmailDigest(w http.ResponseWriter, r *http.Request) {
	p, _ := principalFrom(r.Context())
	var in struct {
		DelayMinutes *int `json:"delay_minutes"`
	}
	if err := decodeJSON(r, &in); err != nil {
		writeError(w, 400, "validation", "bad body")
		return
	}
	v, err := a.svc.Digest.Set(r.Context(), p, in.DelayMinutes)
	if err != nil {
		a.mapError(w, err)
		return
	}
	writeJSON(w, 200, v)
}

// handleConfirmEmailDigest is unauthenticated: the emailed token is the credential.
func (a *API) handleConfirmEmailDigest(w http.ResponseWriter, r *http.Request) {
	if !a.signupGuard(w, r) {
		return
	}
	var in struct {
		Token string `json:"token"`
	}
	if err := decodeJSON(r, &in); err != nil {
		writeError(w, 400, "validation", "bad body")
		return
	}
	if err := a.svc.Digest.Confirm(r.Context(), in.Token); err != nil {
		a.mapError(w, err)
		return
	}
	w.WriteHeader(204)
}
