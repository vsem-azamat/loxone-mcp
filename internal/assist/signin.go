package assist

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"
)

const (
	googleAuthURL  = "https://accounts.google.com/o/oauth2/v2/auth"
	googleTokenURL = "https://oauth2.googleapis.com/token" //nolint:gosec // an address, not a credential
)

// signIn is the OpenID Connect sign-in with Google (authorization code with PKCE).
type signIn struct {
	cfg         *Config
	client      *http.Client
	authURL     string
	tokenURL    string
	redirectURL string
	now         func() time.Time
}

func (s *signIn) url(state, nonce, verifier string) string {
	sum := sha256.Sum256([]byte(verifier))
	return s.authURL + "?" + url.Values{
		"client_id":             {s.cfg.SignIn.ClientID},
		"redirect_uri":          {s.redirectURL},
		"response_type":         {"code"},
		"scope":                 {"openid email"},
		"state":                 {state},
		"nonce":                 {nonce},
		"code_challenge":        {base64.RawURLEncoding.EncodeToString(sum[:])},
		"code_challenge_method": {"S256"},
		"prompt":                {"select_account"},
	}.Encode()
}

var errNotAllowed = errors.New("this Google account may not control this home")

// finish exchanges the code and returns the verified, allowed email address.
func (s *signIn) finish(ctx context.Context, code, nonce, verifier string) (string, error) {
	form := url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {code},
		"redirect_uri":  {s.redirectURL},
		"client_id":     {s.cfg.SignIn.ClientID},
		"client_secret": {s.cfg.SignIn.clientSecret},
		"code_verifier": {verifier},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.tokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	res, err := s.client.Do(req)
	if err != nil {
		return "", fmt.Errorf("google sign-in: %w", err)
	}
	defer res.Body.Close()
	body, err := io.ReadAll(io.LimitReader(res.Body, 64<<10))
	if err != nil {
		return "", fmt.Errorf("google sign-in: %w", err)
	}
	if res.StatusCode != http.StatusOK {
		return "", fmt.Errorf("google sign-in: the token endpoint answered %d", res.StatusCode)
	}
	var tok struct {
		IDToken string `json:"id_token"`
	}
	if err := json.Unmarshal(body, &tok); err != nil {
		return "", errors.New("google sign-in: unreadable answer")
	}
	return s.verify(tok.IDToken, nonce)
}

// verify checks the claims of an ID token. Its signature is not checked: the token comes straight
// from Google's token endpoint over TLS, which OpenID Connect Core 3.1.3.7 accepts instead.
func (s *signIn) verify(idToken, nonce string) (string, error) {
	parts := strings.Split(idToken, ".")
	if len(parts) != 3 {
		return "", errors.New("google sign-in: no ID token")
	}
	b, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return "", errors.New("google sign-in: unreadable ID token")
	}
	var c struct {
		Issuer        string `json:"iss"`
		Audience      string `json:"aud"`
		Expires       int64  `json:"exp"`
		Nonce         string `json:"nonce"`
		Email         string `json:"email"`
		EmailVerified bool   `json:"email_verified"`
		HostedDomain  string `json:"hd"`
	}
	if err := json.Unmarshal(b, &c); err != nil {
		return "", errors.New("google sign-in: unreadable ID token")
	}
	switch {
	case !slices.Contains([]string{"https://accounts.google.com", "accounts.google.com"}, c.Issuer),
		c.Audience != s.cfg.SignIn.ClientID,
		!s.now().Before(time.Unix(c.Expires, 0)),
		nonce == "" || c.Nonce != nonce:
		return "", errors.New("google sign-in: the ID token is not for this sign-in")
	}
	email := strings.ToLower(c.Email)
	_, domain, _ := strings.Cut(email, "@")
	// Google vouches for an address only in gmail.com and in the account's own Workspace domain
	if !c.EmailVerified || (domain != "gmail.com" && !strings.EqualFold(domain, c.HostedDomain)) || !s.cfg.allowed(email) {
		return "", errNotAllowed
	}
	return email, nil
}
