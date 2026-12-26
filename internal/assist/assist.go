package assist

import (
	"context"
	"crypto/subtle"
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
	// maxPending bounds the memory that unauthenticated requests can use.
	maxPending = 1000
	// answerWithin is how long an assistant waits for a write; the write itself goes on.
	answerWithin = 4 * time.Second
	writeTimeout = 30 * time.Second

	cookieName = "__Host-loxone"
)

// login is a sign-in in progress, or a signed-in browser. It lives in memory only, keyed by the
// hash of the state parameter (before the sign-in) or of the cookie (after it).
type login struct {
	expires time.Time
	browser string // hash of the cookie of the browser that started it
	nonce   string
	verify  string
	link    *linkRequest // linking Google Home; nil for the key page
	email   string       // set after the sign-in
	form    string       // the token every form of the page carries
}

// linkRequest is Google's request to link an account.
type linkRequest struct {
	redirectURI string
	state       string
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

	mu       sync.Mutex
	logins   map[string]login    // by hash of the OAuth state
	sessions map[string]login    // by hash of the cookie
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
	return &Server{
		cfg: cfg, home: h, log: log, now: o.Now, grants: g,
		signIn: &signIn{
			cfg: cfg, client: o.HTTPClient, authURL: o.AuthURL, tokenURL: o.TokenURL,
			redirectURL: cfg.PublicURL + "/signin/callback", now: o.Now,
		},
		logins: map[string]login{}, sessions: map[string]login{}, codes: map[string]authCode{},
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

// Run serves until the context ends.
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
	stop := context.AfterFunc(ctx, func() {
		sctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(sctx)
	})
	defer stop()
	if err := srv.Serve(ln); !errors.Is(err, http.ErrServerClosed) {
		return err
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

func (s *Server) loginExpired(l login) bool   { return !s.now().Before(l.expires) }
func (s *Server) codeExpired(c authCode) bool { return !s.now().Before(c.expires) }

func setCookie(w http.ResponseWriter, value string, ttl time.Duration) {
	http.SetCookie(w, &http.Cookie{
		Name: cookieName, Value: value, Path: "/", MaxAge: int(ttl / time.Second),
		Secure: true, HttpOnly: true, SameSite: http.SameSiteLaxMode, // Google's redirect back is cross-site
	})
}

func cookie(r *http.Request) string {
	c, err := r.Cookie(cookieName)
	if err != nil {
		return ""
	}
	return c.Value
}

// startSignIn sends the browser to Google. link is nil for the key page.
func (s *Server) startSignIn(w http.ResponseWriter, r *http.Request, link *linkRequest) {
	state, browser := randomToken(), randomToken()
	l := login{
		expires: s.now().Add(loginTTL), browser: hashToken(browser),
		nonce: randomToken(), verify: randomToken(), link: link,
	}
	if !put(s, s.logins, state, l, s.loginExpired) {
		s.errorPage(w, http.StatusServiceUnavailable, "Too many sign-ins are in progress. Try again in a few minutes.")
		return
	}
	setCookie(w, browser, loginTTL)
	http.Redirect(w, r, s.signIn.url(state, l.nonce, l.verify), http.StatusSeeOther)
}

func (s *Server) signInCallback(w http.ResponseWriter, r *http.Request) {
	l, ok := take(s, s.logins, r.URL.Query().Get("state"))
	if !ok || s.loginExpired(l) || l.browser != hashToken(cookie(r)) {
		s.errorPage(w, http.StatusBadRequest, "This sign-in has expired or was started in another browser. Start again.")
		return
	}
	code := r.URL.Query().Get("code")
	if code == "" {
		s.errorPage(w, http.StatusBadRequest, "The Google sign-in was cancelled.")
		return
	}
	email, err := s.signIn.finish(r.Context(), code, l.nonce, l.verify)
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
	session := randomToken()
	n := login{expires: s.now().Add(sessionTTL), email: email, link: l.link, form: randomToken()}
	if !put(s, s.sessions, session, n, s.loginExpired) {
		s.errorPage(w, http.StatusServiceUnavailable, "Too many people are signed in. Try again later.")
		return
	}
	setCookie(w, session, sessionTTL)
	s.log.Info("signed in", "email", email, "for_google_home", l.link != nil)
	if l.link != nil {
		s.page(w, http.StatusOK, "consent", map[string]any{"Email": email, "Form": n.form})
		return
	}
	http.Redirect(w, r, "/siri", http.StatusSeeOther)
}

// session returns the signed-in browser.
func (s *Server) session(r *http.Request) (login, bool) {
	s.mu.Lock()
	l, ok := s.sessions[hashToken(cookie(r))]
	s.mu.Unlock()
	if !ok || s.loginExpired(l) || !s.cfg.allowed(l.email) {
		return login{}, false
	}
	return l, true
}

// formSession returns the session of a form that this server's page sent.
func (s *Server) formSession(w http.ResponseWriter, r *http.Request) (login, bool) {
	l, ok := s.session(r)
	if !ok || !same(r.PostFormValue("form"), l.form) {
		s.errorPage(w, http.StatusForbidden, "The page has expired. Start again.")
		return login{}, false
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
func inTime(ctx context.Context, log *slog.Logger, write func(ctx context.Context) error) (done bool, err error) {
	wctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), writeTimeout)
	ch := make(chan error, 1)
	go func() {
		defer cancel()
		defer func() {
			if p := recover(); p != nil {
				log.Error("write panicked", "panic", fmt.Sprint(p), "stack", string(debug.Stack()))
				ch <- errors.New("internal error")
			}
		}()
		ch <- write(wctx)
	}()
	t := time.NewTimer(answerWithin)
	defer t.Stop()
	select {
	case err := <-ch:
		return true, err
	case <-t.C:
		return false, nil
	}
}
