package assist

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"path/filepath"
	"runtime/debug"
	"strings"
	"sync"
	"time"

	"github.com/vsem-azamat/loxone-mcp/internal/home"
	"github.com/vsem-azamat/loxone-mcp/internal/server"
)

// Home is what the assistants need from package server.
type Home interface {
	View(ctx context.Context) (home.States, error)
	Connected() bool
	SetLights(ctx context.Context, client string, in server.LightsInput) (*server.Outcome, error)
	SetBlinds(ctx context.Context, client string, in server.BlindsInput) (*server.Outcome, error)
	SetClimate(ctx context.Context, client string, in server.ClimateInput) (*server.Outcome, error)
	SetDevice(ctx context.Context, client string, in server.DeviceInput) (*server.Outcome, error)
}

const (
	loginTTL   = 10 * time.Minute // a sign-in, a consent page, an authorization code
	sessionTTL = 30 * time.Minute // the key page
	maxPending = 1000             // sessions, and codes, kept in memory
	// answerWithin is how long an assistant waits for a write; the write itself goes on.
	answerWithin = 4 * time.Second
	writeTimeout = 30 * time.Second
	stopWithin   = 15 * time.Second // for requests and writes that run when the server stops

	sessionCookie = "__Host-loxone"
	loginCookie   = "__Host-loxone-login"
	maxCookie     = 3800 // browsers keep about 4 KB
)

// login is a sign-in in progress. It lives in the browser, in a sealed cookie, so that requests
// from strangers take no memory here.
type login struct {
	Expires time.Time    `json:"e"`
	State   string       `json:"s"`
	Nonce   string       `json:"n"`
	Verify  string       `json:"v"`
	Link    *linkRequest `json:"l,omitempty"` // linking Google Home; nil for the key page
}

// linkRequest is Google's request to link an account.
type linkRequest struct {
	RedirectURI string `json:"r"`
	State       string `json:"s"`
}

// session is a signed-in browser. It lives in memory, keyed by the hash of the cookie.
type session struct {
	expires time.Time
	email   string
	form    string       // the token every form of the page carries
	link    *linkRequest // set while the consent page is open
}

type authCode struct {
	expires     time.Time
	email       string
	redirectURI string
}

// Server is the HTTP side of the assistants.
type Server struct {
	cfg    *Config
	home   Home
	log    *slog.Logger
	now    func() time.Time
	signIn *signIn
	grants *grants
	seal   cipher.AEAD    // of the login cookie; the key lasts as long as the process
	writes sync.WaitGroup // writes that run, also those whose answer was not waited for

	mu       sync.Mutex
	sessions map[string]session  // by hash of the cookie
	codes    map[string]authCode // by hash of the code
}

// Options are for tests; the zero value is the real thing.
type Options struct {
	HTTPClient *http.Client
	AuthURL    string
	TokenURL   string
	Now        func() time.Time
}

// New returns the server. Issued tokens are kept (hashed) in stateDir.
func New(cfg *Config, h Home, stateDir string, log *slog.Logger, o Options) (*Server, error) {
	if o.HTTPClient == nil {
		o.HTTPClient = &http.Client{
			Timeout:       15 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		}
	}
	if o.AuthURL == "" {
		o.AuthURL = googleAuthURL
	}
	if o.TokenURL == "" {
		o.TokenURL = googleTokenURL
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	g, err := openGrants(filepath.Join(stateDir, "grants.json"), o.Now)
	if err != nil {
		return nil, err
	}
	// an address taken off the list and put back later must not revive its old tokens
	if err := g.keepOnly(cfg.allowed); err != nil {
		return nil, err
	}
	var key [32]byte
	_, _ = rand.Read(key[:])
	block, err := aes.NewCipher(key[:])
	if err != nil {
		return nil, err
	}
	seal, err := cipher.NewGCMWithRandomNonce(block)
	if err != nil {
		return nil, err
	}
	return &Server{
		cfg: cfg, seal: seal, home: h, log: log, now: o.Now, grants: g,
		signIn: &signIn{
			cfg: cfg, client: o.HTTPClient, authURL: o.AuthURL, tokenURL: o.TokenURL,
			redirectURL: cfg.PublicURL + "/signin/callback", now: o.Now,
		},
		sessions: map[string]session{}, codes: map[string]authCode{},
	}, nil
}

// Handler returns the HTTP handler.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { fmt.Fprintln(w, "ok") })
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, "/siri", http.StatusSeeOther) })
	mux.HandleFunc("GET /signin/callback", s.signInCallback)
	mux.HandleFunc("GET /siri", s.siriPage)
	mux.HandleFunc("POST /siri/keys", s.siriKeys)
	mux.HandleFunc("POST /siri/{tool}", s.siriCommand)
	if s.cfg.GoogleHome != nil {
		mux.HandleFunc("GET /oauth/authorize", s.authorize)
		mux.HandleFunc("POST /oauth/consent", s.consent)
		mux.HandleFunc("POST /oauth/token", s.token)
		mux.HandleFunc("POST /google/fulfillment", s.fulfillment)
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if p := recover(); p != nil {
				s.log.Error("request panicked", "path", r.URL.Path, "panic", fmt.Sprint(p), "stack", string(debug.Stack()))
				http.Error(w, "internal error", http.StatusInternalServerError)
			}
		}()
		h := w.Header()
		h.Set("Cache-Control", "no-store")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Frame-Options", "DENY")
		// the consent form is answered with a redirect to Google, which form-action covers too
		h.Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; base-uri 'none'; frame-ancestors 'none'; form-action 'self' https://oauth-redirect.googleusercontent.com https://oauth-redirect-sandbox.googleusercontent.com")
		r.Body = http.MaxBytesReader(w, r.Body, 256<<10)
		mux.ServeHTTP(w, r)
	})
}

// Run serves until the context ends, then lets the running requests and writes finish.
func (s *Server) Run(ctx context.Context) error {
	var lc net.ListenConfig
	ln, err := lc.Listen(ctx, "tcp", s.cfg.Listen)
	if err != nil {
		return err
	}
	srv := &http.Server{
		Handler: s.Handler(), ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 15 * time.Second,
		WriteTimeout: writeTimeout, IdleTimeout: 2 * time.Minute, MaxHeaderBytes: 32 << 10,
	}
	s.log.Info("assistants serving", "listen", ln.Addr().String(), "url", s.cfg.PublicURL, "google_home", s.cfg.GoogleHome != nil)
	failed := make(chan error, 1)
	go func() { failed <- srv.Serve(ln) }()
	select {
	case err := <-failed:
		return err
	case <-ctx.Done():
	}
	sctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), stopWithin)
	defer cancel()
	_ = srv.Shutdown(sctx)
	finished := make(chan struct{})
	go func() { s.writes.Wait(); close(finished) }()
	select {
	case <-finished:
	case <-sctx.Done():
		s.log.Warn("stopped while a write was still running")
	}
	return nil
}

// put stores a value for a limited time; it reports false when too many are pending.
func put[T any](s *Server, m map[string]T, key string, v T, expired func(T) bool) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(m) >= maxPending {
		for k, old := range m {
			if expired(old) {
				delete(m, k)
			}
		}
		if len(m) >= maxPending {
			return false
		}
	}
	m[hashToken(key)] = v
	return true
}

// take returns a stored value once.
func take[T any](s *Server, m map[string]T, key string) (T, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	h := hashToken(key)
	v, ok := m[h]
	delete(m, h)
	return v, ok
}

func (s *Server) sessionExpired(l session) bool { return !s.now().Before(l.expires) }
func (s *Server) codeExpired(c authCode) bool   { return !s.now().Before(c.expires) }

func setCookie(w http.ResponseWriter, name, value string, ttl time.Duration) {
	http.SetCookie(w, &http.Cookie{
		Name: name, Value: value, Path: "/", MaxAge: int(ttl / time.Second),
		Secure: true, HttpOnly: true, SameSite: http.SameSiteLaxMode, // Google's redirect back is cross-site
	})
}

func cookie(r *http.Request, name string) string {
	c, err := r.Cookie(name)
	if err != nil {
		return ""
	}
	return c.Value
}

// startSignIn sends the browser to Google. link is nil for the key page.
func (s *Server) startSignIn(w http.ResponseWriter, r *http.Request, link *linkRequest) {
	l := login{Expires: s.now().Add(loginTTL), State: randomToken(), Nonce: randomToken(), Verify: randomToken(), Link: link}
	b, err := json.Marshal(l)
	if err != nil {
		s.errorPage(w, http.StatusInternalServerError, "The sign-in could not be started.")
		return
	}
	sealed := base64.RawURLEncoding.EncodeToString(s.seal.Seal(nil, nil, b, nil)) //nolint:gosec // this AEAD makes a random nonce itself
	if len(sealed) > maxCookie {
		s.errorPage(w, http.StatusBadRequest, "The request is too long.")
		return
	}
	setCookie(w, loginCookie, sealed, loginTTL)
	http.Redirect(w, r, s.signIn.url(l.State, l.Nonce, l.Verify), http.StatusSeeOther)
}

// startedLogin returns the sign-in this browser started, if state belongs to it.
func (s *Server) startedLogin(r *http.Request, state string) (login, bool) {
	var l login
	sealed, err := base64.RawURLEncoding.DecodeString(cookie(r, loginCookie))
	if err != nil {
		return l, false
	}
	b, err := s.seal.Open(nil, nil, sealed, nil)
	if err != nil || json.Unmarshal(b, &l) != nil {
		return l, false
	}
	return l, same(state, l.State) && s.now().Before(l.Expires)
}

func (s *Server) signInCallback(w http.ResponseWriter, r *http.Request) {
	l, ok := s.startedLogin(r, r.URL.Query().Get("state"))
	if !ok {
		s.errorPage(w, http.StatusBadRequest, "This sign-in has expired or was started in another browser. Start again.")
		return
	}
	setCookie(w, loginCookie, "", -time.Second)
	code := r.URL.Query().Get("code")
	if code == "" {
		s.errorPage(w, http.StatusBadRequest, "The Google sign-in was cancelled.")
		return
	}
	email, err := s.signIn.finish(r.Context(), code, l.Nonce, l.Verify)
	if errors.Is(err, errNotAllowed) {
		s.log.Warn("sign-in refused: the account is not on the list")
		s.errorPage(w, http.StatusForbidden, "This Google account may not control this home.")
		return
	}
	if err != nil {
		s.log.Warn("sign-in failed", "err", err.Error())
		s.errorPage(w, http.StatusBadGateway, "The Google sign-in failed. Try again.")
		return
	}
	id := randomToken()
	n := session{expires: s.now().Add(sessionTTL), email: email, link: l.Link, form: randomToken()}
	if !put(s, s.sessions, id, n, s.sessionExpired) {
		s.errorPage(w, http.StatusServiceUnavailable, "Too many people are signed in. Try again later.")
		return
	}
	setCookie(w, sessionCookie, id, sessionTTL)
	s.log.Info("signed in", "email", email, "for_google_home", l.Link != nil)
	if l.Link != nil {
		s.page(w, http.StatusOK, "consent", map[string]any{"Email": email, "Form": n.form})
		return
	}
	http.Redirect(w, r, "/siri", http.StatusSeeOther)
}

// session returns the signed-in browser.
func (s *Server) session(r *http.Request) (session, bool) {
	s.mu.Lock()
	l, ok := s.sessions[hashToken(cookie(r, sessionCookie))]
	s.mu.Unlock()
	if !ok || s.sessionExpired(l) || !s.cfg.allowed(l.email) {
		return session{}, false
	}
	return l, true
}

// formSession returns the session of a form that this server's page sent.
func (s *Server) formSession(w http.ResponseWriter, r *http.Request) (session, bool) {
	l, ok := s.session(r)
	if !ok || !same(r.PostFormValue("form"), l.form) {
		s.errorPage(w, http.StatusForbidden, "The page has expired. Start again.")
		return session{}, false
	}
	return l, true
}

func same(a, b string) bool {
	return b != "" && subtle.ConstantTimeCompare([]byte(hashToken(a)), []byte(hashToken(b))) == 1
}

// bearer returns whose token the request carries.
func (s *Server) bearer(r *http.Request, kind string) (string, bool) {
	scheme, token, _ := strings.Cut(r.Header.Get("Authorization"), " ")
	if !strings.EqualFold(scheme, "Bearer") {
		return "", false
	}
	email, ok := s.grants.lookup(kind, strings.TrimSpace(token))
	// a person removed from the list loses access at once
	if !ok || !s.cfg.allowed(email) {
		return "", false
	}
	return email, true
}

// inTime runs a write to its end, but waits for it only as long as an assistant does. done is
// false when it is still running.
func (s *Server) inTime(ctx context.Context, write func(ctx context.Context) error) (done bool, err error) {
	wctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), writeTimeout)
	ch := make(chan error, 1)
	s.writes.Go(func() {
		defer cancel()
		defer func() {
			if p := recover(); p != nil {
				s.log.Error("write panicked", "panic", fmt.Sprint(p), "stack", string(debug.Stack()))
				ch <- errors.New("internal error")
			}
		}()
		ch <- write(wctx)
	})
	t := time.NewTimer(answerWithin)
	defer t.Stop()
	select {
	case err := <-ch:
		return true, err
	case <-t.C:
		return false, nil
	}
}
