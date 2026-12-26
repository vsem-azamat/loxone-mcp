package assist

import (
	"encoding/json"
	"net/http"
	"net/url"
	"time"
)

// redirectURIs are the only two addresses Google Home account linking uses.
func (g *GoogleHomeConfig) validRedirect(uri string) bool {
	return uri == "https://oauth-redirect.googleusercontent.com/r/"+g.ProjectID ||
		uri == "https://oauth-redirect-sandbox.googleusercontent.com/r/"+g.ProjectID
}

// authorize is the OAuth authorization endpoint: the Google Home app opens it to link the home.
func (s *Server) authorize(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	g := s.cfg.GoogleHome
	// a request that is not from the integration is never redirected
	if q.Get("client_id") != g.ClientID || !g.validRedirect(q.Get("redirect_uri")) || q.Get("response_type") != "code" {
		s.errorPage(w, http.StatusBadRequest, "This is not a valid request to link Google Home.")
		return
	}
	s.startSignIn(w, r, &linkRequest{redirectURI: q.Get("redirect_uri"), state: q.Get("state")})
}

// consent answers the consent page with an authorization code.
func (s *Server) consent(w http.ResponseWriter, r *http.Request) {
	l, ok := s.formSession(w, r)
	if !ok {
		return
	}
	take(s, s.sessions, cookie(r)) // a consent page is answered once
	setCookie(w, "", -time.Second)
	if l.link == nil {
		s.errorPage(w, http.StatusBadRequest, "There is no request to link Google Home.")
		return
	}
	answer := url.Values{"state": {l.link.state}}
	if r.PostFormValue("answer") == "allow" {
		code := randomToken()
		c := authCode{expires: s.now().Add(loginTTL), email: l.email, redirectURI: l.link.redirectURI}
		if !put(s, s.codes, code, c, s.codeExpired) {
			s.errorPage(w, http.StatusServiceUnavailable, "Too many requests. Try again in a few minutes.")
			return
		}
		answer.Set("code", code)
	} else {
		answer.Set("error", "access_denied")
	}
	http.Redirect(w, r, l.link.redirectURI+"?"+answer.Encode(), http.StatusSeeOther)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// token is the OAuth token endpoint, called by Google's servers.
func (s *Server) token(w http.ResponseWriter, r *http.Request) {
	refuse := func(status int, code string) {
		s.log.Warn("token request refused", "error", code)
		writeJSON(w, status, map[string]string{"error": code})
	}
	if err := r.ParseForm(); err != nil {
		refuse(http.StatusBadRequest, "invalid_request")
		return
	}
	id, secret, basic := r.BasicAuth()
	if !basic {
		id, secret = r.PostForm.Get("client_id"), r.PostForm.Get("client_secret")
	}
	if g := s.cfg.GoogleHome; !same(id, g.ClientID) || !same(secret, g.clientSecret) {
		refuse(http.StatusUnauthorized, "invalid_client")
		return
	}
	answer := map[string]any{"token_type": "Bearer", "expires_in": int(accessTTL / time.Second)}
	var email string
	switch r.PostForm.Get("grant_type") {
	case "authorization_code":
		c, ok := take(s, s.codes, r.PostForm.Get("code"))
		if !ok || s.codeExpired(c) || c.redirectURI != r.PostForm.Get("redirect_uri") || !s.cfg.allowed(c.email) {
			refuse(http.StatusBadRequest, "invalid_grant")
			return
		}
		email = c.email
		refresh, err := s.grants.issue(grantRefresh, email, 0)
		if err != nil {
			s.log.Error("token not issued", "err", err.Error())
			refuse(http.StatusInternalServerError, "server_error")
			return
		}
		answer["refresh_token"] = refresh
		s.log.Info("google home linked", "email", email)
	case "refresh_token":
		var ok bool
		if email, ok = s.grants.lookup(grantRefresh, r.PostForm.Get("refresh_token")); !ok || !s.cfg.allowed(email) {
			refuse(http.StatusBadRequest, "invalid_grant")
			return
		}
	default:
		refuse(http.StatusBadRequest, "unsupported_grant_type")
		return
	}
	access, err := s.grants.issue(grantAccess, email, accessTTL)
	if err != nil {
		s.log.Error("token not issued", "err", err.Error())
		refuse(http.StatusInternalServerError, "server_error")
		return
	}
	answer["access_token"] = access
	writeJSON(w, http.StatusOK, answer)
}
