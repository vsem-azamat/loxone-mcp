package assist_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/vsem-azamat/loxone-mcp/internal/assist"
	"github.com/vsem-azamat/loxone-mcp/internal/fakems"
	"github.com/vsem-azamat/loxone-mcp/internal/home"
	"github.com/vsem-azamat/loxone-mcp/internal/loxone"
	"github.com/vsem-azamat/loxone-mcp/internal/server"
	"github.com/vsem-azamat/loxone-mcp/internal/structure"
)

const overlay = `
rooms:
  "01000000-0000-0001-ffff000000000001": {id: living, name: Living room}
  "01000000-0000-0002-ffff000000000001": {id: bedroom, name: Bedroom}
devices:
  "10000000-0000-0001-ffff000000000001": {id: living.light, name: Living light, aliases: [lounge lamp], safety: control}
  "10000000-0000-0002-ffff000000000001": {id: bedroom.light, name: Bedroom light}
  "20000000-0000-0001-ffff000000000001": {id: living.blind, name: Living blind, safety: control}
  "30000000-0000-0001-ffff000000000001": {id: living.climate, name: Living climate, safety: control, range: {min: 18, max: 25}}
  "40000000-0000-0001-ffff000000000001": {id: bedroom.towel, name: Towel rail, safety: control, google_home: false}
  "50000000-0000-0001-ffff000000000001": {id: fan, name: Fan, safety: control, tags: [ventilation], options: {"1": low}, deny_options: ["0"]}
  "70000000-0000-0001-ffff000000000001": {id: house.smoke, name: Smoke alarm, safety: control}
`

const (
	light    = "10000000-0000-0001-ffff000000000001"
	readOnly = "10000000-0000-0002-ffff000000000001"
	blind    = "20000000-0000-0001-ffff000000000001"
	climate  = "30000000-0000-0001-ffff000000000001"
	towel    = "40000000-0000-0001-ffff000000000001"
	fan      = "50000000-0000-0001-ffff000000000001"
	smoke    = "70000000-0000-0001-ffff000000000001"

	moods    = "10000000-0000-0001-ffff0000000000a3"
	active   = "10000000-0000-0001-ffff0000000000a2"
	position = "20000000-0000-0001-ffff0000000000a4"
	down     = "20000000-0000-0001-ffff0000000000a3"
	target   = "20000000-0000-0001-ffff0000000000aa"
	output   = "50000000-0000-0001-ffff0000000000a2"
	room     = "30000000-0000-0001-ffff0000000000a2"
	setpoint = "30000000-0000-0001-ffff0000000000a3"
	mode     = "30000000-0000-0001-ffff0000000000a7"
	current  = "30000000-0000-0001-ffff0000000000ab"

	redirect = "https://oauth-redirect.googleusercontent.com/r/test-project"
	owner    = "owner@gmail.com"
)

type env struct {
	ts     *httptest.Server
	web    *http.Client // a browser: keeps cookies, does not follow redirects
	google *fakeGoogle
	logs   *bytes.Buffer
	sent   chan string
	dir    string
	as     *assist.Server
	ms     *fakems.Server
	quiet  atomic.Bool // the Miniserver takes commands without publishing a state
	slow   atomic.Bool // the Miniserver takes a second for a command
}

// fakeGoogle is Google's sign-in: its token endpoint answers with the claims of the test.
type fakeGoogle struct {
	*httptest.Server
	email    string
	verified bool
	nonce    string
	change   func(claims map[string]any)
	form     url.Values
}

func newGoogle(t *testing.T) *fakeGoogle {
	g := &fakeGoogle{email: owner, verified: true}
	g.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		g.form = r.PostForm
		claims := map[string]any{
			"iss": "https://accounts.google.com", "aud": "signin-id", "exp": time.Now().Add(time.Hour).Unix(),
			"nonce": g.nonce, "email": g.email, "email_verified": g.verified,
		}
		if g.change != nil {
			g.change(claims)
		}
		b, _ := json.Marshal(claims)
		_ = json.NewEncoder(w).Encode(map[string]string{"id_token": "e30." + base64.RawURLEncoding.EncodeToString(b) + ".sig"})
	}))
	t.Cleanup(g.Close)
	return g
}

func setup(t *testing.T) *env {
	t.Helper()
	e := &env{google: newGoogle(t), logs: &bytes.Buffer{}, sent: make(chan string, 50), dir: t.TempDir()}
	ms := fakems.New(map[string]float64{position: 0.25, room: 20.5, setpoint: 19.5, current: 1}, map[string]string{
		moods: `[{"name":"Bright","id":777},{"name":"Off","id":778}]`, active: "[777]",
	})
	e.ms = ms
	t.Cleanup(ms.Close)
	ms.SetEffect(func(uuid, cmd string) (map[string]float64, map[string]string, int) {
		e.sent <- uuid[:18] + " " + cmd
		if e.slow.Load() {
			time.Sleep(time.Second)
		}
		if e.quiet.Load() {
			return nil, nil, 0
		}
		switch parts := strings.Split(cmd, "/"); {
		case cmd == "changeTo/778":
			return nil, map[string]string{active: "[778]"}, 0
		case cmd == "FullDown":
			return map[string]float64{position: 0.25, down: 1, target: 1}, nil, 0
		case strings.HasPrefix(uuid, blind[:18]):
			return map[string]float64{position: 0.25, down: 0}, nil, 0
		case parts[0] == "override":
			id, _ := strconv.ParseFloat(parts[1], 64)
			temperature, _ := strconv.ParseFloat(parts[3], 64)
			return map[string]float64{mode: id, setpoint: temperature}, nil, 0
		case uuid == fan:
			return map[string]float64{output: 1}, nil, 0
		}
		return nil, nil, 0
	})
	ov, err := home.ParseOverlay([]byte(overlay))
	if err != nil {
		t.Fatal(err)
	}
	log := slog.New(slog.NewJSONHandler(e.logs, nil))
	var srv *server.Server
	client := loxone.New(loxone.Config{
		URL: ms.URL, User: fakems.User, Password: fakems.Password, HTTPClient: ms.Client(),
		OnStructure: func(f *structure.File) { srv.SetStructure(f) },
	})
	srv = server.New(client, server.Options{Overlay: ov, SettleWait: 200 * time.Millisecond})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { _ = client.Run(ctx); close(done) }()
	t.Cleanup(func() { cancel(); <-done })
	wctx, wcancel := context.WithTimeout(ctx, 5*time.Second)
	defer wcancel()
	if err := client.WaitReady(wctx); err != nil {
		t.Fatal(err)
	}

	write := func(name, text string) string {
		p := filepath.Join(e.dir, name)
		if err := os.WriteFile(p, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	write("signin", "signin-secret\n")
	write("home", "home-secret\n")
	// TLS, because the cookie is Secure
	e.ts = httptest.NewUnstartedServer(nil)
	cfg, err := assist.LoadConfig(write("assist.yaml", `
listen: 127.0.0.1:0
public_url: https://home.example.com
sign_in: {client_id: signin-id, client_secret_file: signin, emails: [Owner@gmail.com, worker@example.com]}
google_home: {project_id: test-project, client_id: home-id, client_secret_file: home}
`))
	if err != nil {
		t.Fatal(err)
	}
	as, err := assist.New(cfg, srv, e.dir, log, assist.Options{AuthURL: "https://google.test/auth", TokenURL: e.google.URL})
	if err != nil {
		t.Fatal(err)
	}
	e.as = as
	e.ts.Config.Handler = as.Handler()
	e.ts.StartTLS()
	t.Cleanup(e.ts.Close)
	e.web = e.browser()
	return e
}

func (e *env) browser() *http.Client {
	c := *e.ts.Client()
	c.Jar, _ = cookiejar.New(nil)
	c.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &c
}

func do(t *testing.T, c *http.Client, method, u string, header map[string]string, body string) (*http.Response, string) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), method, u, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	for k, v := range header {
		req.Header.Set(k, v)
	}
	res, err := c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	return res, string(b)
}

var form = map[string]string{"Content-Type": "application/x-www-form-urlencoded"}

func authorizeURL(e *env, id, redirectURI string) string {
	return e.ts.URL + "/oauth/authorize?" + url.Values{
		"client_id": {id}, "redirect_uri": {redirectURI}, "state": {"google state"}, "response_type": {"code"},
	}.Encode()
}

// signIn starts at u and returns the answer of the sign-in callback.
func (e *env) signIn(t *testing.T, c *http.Client, u string) (*http.Response, string) {
	t.Helper()
	res, body := do(t, c, "GET", u, nil, "")
	loc, _ := res.Location()
	if loc == nil || loc.Host != "google.test" {
		t.Fatalf("no redirect to Google: %d %s", res.StatusCode, body)
	}
	q := loc.Query()
	if q.Get("code_challenge") == "" || q.Get("redirect_uri") != "https://home.example.com/signin/callback" {
		t.Fatalf("sign-in request %v", q)
	}
	e.google.nonce = q.Get("nonce")
	return do(t, c, "GET", e.ts.URL+"/signin/callback?code=google-code&state="+q.Get("state"), nil, "")
}

var formToken = regexp.MustCompile(`name="form" value="([^"]+)"`)

func (e *env) consent(t *testing.T, answer string) url.Values {
	t.Helper()
	res, body := e.signIn(t, e.web, authorizeURL(e, "home-id", redirect))
	m := formToken.FindStringSubmatch(body)
	if res.StatusCode != http.StatusOK || m == nil || !strings.Contains(body, owner) {
		t.Fatalf("consent page: %d %s", res.StatusCode, body)
	}
	post := url.Values{"form": {m[1]}, "answer": {answer}}.Encode()
	res, body = do(t, e.web, "POST", e.ts.URL+"/oauth/consent", form, post)
	loc, _ := res.Location()
	if loc == nil || !strings.HasPrefix(loc.String(), redirect+"?") || loc.Query().Get("state") != "google state" {
		t.Fatalf("consent answer: %d %v %s", res.StatusCode, loc, body)
	}
	if again, _ := do(t, e.web, "POST", e.ts.URL+"/oauth/consent", form, post); again.StatusCode != http.StatusForbidden {
		t.Fatalf("consent answered twice: %d", again.StatusCode)
	}
	return loc.Query()
}

func (e *env) token(t *testing.T, v url.Values) (map[string]any, int) {
	t.Helper()
	for k, d := range map[string]string{"client_id": "home-id", "client_secret": "home-secret"} {
		if !v.Has(k) {
			v.Set(k, d)
		}
	}
	res, body := do(t, e.ts.Client(), "POST", e.ts.URL+"/oauth/token", form, v.Encode())
	var out map[string]any
	_ = json.Unmarshal([]byte(body), &out)
	return out, res.StatusCode
}

func (e *env) link(t *testing.T) (access, refresh string) {
	t.Helper()
	code := e.consent(t, "allow").Get("code")
	out, status := e.token(t, url.Values{"grant_type": {"authorization_code"}, "code": {code}, "redirect_uri": {redirect}})
	if status != 200 {
		t.Fatalf("token: %d %v", status, out)
	}
	return out["access_token"].(string), out["refresh_token"].(string)
}

func (e *env) intent(t *testing.T, access, intent, payload string) (map[string]any, int) {
	t.Helper()
	if payload == "" {
		payload = "{}"
	}
	res, body := do(t, e.ts.Client(), "POST", e.ts.URL+"/google/fulfillment", map[string]string{"Authorization": "Bearer " + access},
		`{"requestId":"r1","inputs":[{"intent":"action.devices.`+intent+`","payload":`+payload+`}]}`)
	var out struct {
		RequestID string         `json:"requestId"`
		Payload   map[string]any `json:"payload"`
	}
	_ = json.Unmarshal([]byte(body), &out)
	return out.Payload, res.StatusCode
}

func TestLinkingAndTokens(t *testing.T) {
	e := setup(t)
	access, refresh := e.link(t)
	if e.google.form.Get("code_verifier") == "" || e.google.form.Get("client_secret") != "signin-secret" {
		t.Fatalf("sign-in exchange %v", e.google.form)
	}
	if _, status := e.intent(t, access, "SYNC", ""); status != 200 {
		t.Fatalf("sync with a fresh token: %d", status)
	}
	for _, bad := range []string{"", "nope", refresh} {
		if _, status := e.intent(t, bad, "SYNC", ""); status != http.StatusUnauthorized {
			t.Fatalf("token %q accepted: %d", bad, status)
		}
	}
	out, status := e.token(t, url.Values{"grant_type": {"refresh_token"}, "refresh_token": {refresh}})
	if status != 200 || out["access_token"] == access || out["refresh_token"] != nil {
		t.Fatalf("refresh: %d %v", status, out)
	}
	b, _ := os.ReadFile(filepath.Join(e.dir, "grants.json"))
	for _, secret := range []string{access, refresh} {
		if bytes.Contains(b, []byte(secret)) || strings.Contains(e.logs.String(), secret) {
			t.Fatal("a token is stored or logged in the clear")
		}
	}
	if _, status := e.intent(t, access, "DISCONNECT", ""); status != 200 {
		t.Fatalf("disconnect: %d", status)
	}
	if _, status := e.intent(t, access, "SYNC", ""); status != http.StatusUnauthorized {
		t.Fatalf("access token works after the disconnect: %d", status)
	}
	if _, status := e.token(t, url.Values{"grant_type": {"refresh_token"}, "refresh_token": {refresh}}); status != 400 {
		t.Fatalf("refresh token works after the disconnect: %d", status)
	}
}

func TestTokenRefusals(t *testing.T) {
	e := setup(t)
	code := e.consent(t, "allow").Get("code")
	grant := func(change map[string]string) url.Values {
		v := url.Values{"grant_type": {"authorization_code"}, "code": {code}, "redirect_uri": {redirect}}
		for k, x := range change {
			v.Set(k, x)
		}
		return v
	}
	for _, c := range []struct {
		change map[string]string
		status int
		err    string
	}{
		{map[string]string{"client_secret": "wrong"}, 401, "invalid_client"},
		{map[string]string{"client_id": "wrong"}, 401, "invalid_client"},
		{map[string]string{"code": "wrong"}, 400, "invalid_grant"},
		{map[string]string{"grant_type": "password"}, 400, "unsupported_grant_type"},
		{map[string]string{"redirect_uri": "https://evil.example.com"}, 400, "invalid_grant"},
		{nil, 400, "invalid_grant"}, // the failed attempt used the code up
	} {
		out, status := e.token(t, grant(c.change))
		if status != c.status || out["error"] != c.err {
			t.Errorf("%v: %d %v", c.change, status, out)
		}
	}
	if q := e.consent(t, "deny"); q.Get("error") != "access_denied" || q.Get("code") != "" {
		t.Errorf("denied consent: %v", q)
	}
}

func TestSignInRefusals(t *testing.T) {
	e := setup(t)
	for name, u := range map[string]string{
		"wrong client":   authorizeURL(e, "other", redirect),
		"wrong redirect": authorizeURL(e, "home-id", redirect+"-other"),
	} {
		if res, _ := do(t, e.web, "GET", u, nil, ""); res.StatusCode != http.StatusBadRequest {
			t.Errorf("%s: %d", name, res.StatusCode)
		}
	}
	for name, change := range map[string]func(map[string]any){
		"not on the list":  func(c map[string]any) { c["email"] = "stranger@gmail.com" },
		"not verified":     func(c map[string]any) { c["email_verified"] = false },
		"not vouched for":  func(c map[string]any) { c["email"] = "worker@example.com" },
		"other audience":   func(c map[string]any) { c["aud"] = "other" },
		"other issuer":     func(c map[string]any) { c["iss"] = "https://evil.example.com" },
		"expired":          func(c map[string]any) { c["exp"] = time.Now().Add(-time.Minute).Unix() },
		"replayed (nonce)": func(c map[string]any) { c["nonce"] = "other" },
	} {
		e.google.change = change
		if res, body := e.signIn(t, e.browser(), e.ts.URL+"/siri"); res.StatusCode < 400 || strings.Contains(body, "<form") {
			t.Errorf("%s: %d", name, res.StatusCode)
		}
	}
	e.google.change = func(c map[string]any) { c["email"], c["hd"] = "worker@example.com", "example.com" }
	if res, _ := e.signIn(t, e.browser(), e.ts.URL+"/siri"); res.StatusCode != http.StatusSeeOther {
		t.Errorf("a Workspace account of its own domain: %d", res.StatusCode)
	}
	e.google.change = nil

	// a sign-in started in one browser cannot be finished in another
	res, _ := do(t, e.browser(), "GET", e.ts.URL+"/siri", nil, "")
	loc, _ := res.Location()
	e.google.nonce = loc.Query().Get("nonce")
	if res, _ := do(t, e.browser(), "GET", e.ts.URL+"/signin/callback?code=x&state="+loc.Query().Get("state"), nil, ""); res.StatusCode != http.StatusBadRequest {
		t.Errorf("sign-in finished in another browser: %d", res.StatusCode)
	}
}

func TestSyncAndQuery(t *testing.T) {
	e := setup(t)
	access, _ := e.link(t)
	p, _ := e.intent(t, access, "SYNC", "")
	devices := map[string]map[string]any{}
	for _, d := range p["devices"].([]any) {
		m := d.(map[string]any)
		devices[m["id"].(string)] = m
	}
	if len(devices) != 4 || devices[light] == nil || devices[blind] == nil || devices[climate] == nil || devices[fan] == nil {
		t.Fatalf("synced %v", devices)
	}
	if strings.Contains(p["agentUserId"].(string), "@") {
		t.Error("the agent user id shows the address")
	}
	speeds, _ := json.Marshal(devices[fan]["attributes"])
	if strings.Contains(string(speeds), "OFF") || !strings.Contains(string(speeds), `"low"`) {
		t.Errorf("fan speeds %s", speeds)
	}
	p, _ = e.intent(t, access, "QUERY", `{"devices":[{"id":"`+light+`"},{"id":"`+blind+`"},{"id":"`+smoke+`"},{"id":"`+climate+`"}]}`)
	st := p["devices"].(map[string]any)
	get := func(id, key string) any { return st[id].(map[string]any)[key] }
	if get(light, "on") != true || get(blind, "openPercent") != 75.0 {
		t.Errorf("states %v", st)
	}
	if get(smoke, "errorCode") != "deviceNotFound" || get(climate, "thermostatTemperatureSetpoint") != 19.5 || get(climate, "thermostatMode") != "heat" {
		t.Errorf("states %v", st)
	}
}

func TestExecute(t *testing.T) {
	e := setup(t)
	access, _ := e.link(t)
	for _, c := range []struct {
		device, command, params, status, code, sent string
	}{
		{light, "OnOff", `{"on":false}`, "SUCCESS", "", "10000000-0000-0001 changeTo/778"},
		{blind, "OpenClose", `{"openPercent":40}`, "SUCCESS", "", "20000000-0000-0001 manualPosition/60"},
		{blind, "OpenCloseRelative", `{"openRelativePercent":-25}`, "SUCCESS", "", "20000000-0000-0001 manualPosition/50"},
		{blind, "RotateAbsolute", `{"rotationPercent":100}`, "SUCCESS", "", "20000000-0000-0001 manualLamelle/0"},
		{blind, "StartStop", `{"start":false}`, "SUCCESS", "", "20000000-0000-0001 stop"},
		{blind, "OpenClose", `{"openPercent":0}`, "SUCCESS", "", "20000000-0000-0001 FullDown"},
		{fan, "SetFanSpeed", `{"fanSpeed":"1"}`, "SUCCESS", "", "50000000-0000-0001 1"},
		{fan, "SetFanSpeed", `{"fanSpeed":"0"}`, "ERROR", "actionNotAvailable", ""},
		{fan, "OnOff", `{"on":false}`, "ERROR", "functionNotSupported", ""},
		{climate, "ThermostatTemperatureSetpoint", `{"thermostatTemperatureSetpoint":30}`, "ERROR", "valueOutOfRange", ""},
		{climate, "ThermostatSetMode", `{"thermostatMode":"heat"}`, "SUCCESS", "", ""},
		{climate, "ThermostatSetMode", `{"thermostatMode":"cool"}`, "ERROR", "functionNotSupported", ""},
		{climate, "ThermostatSetMode", `{"thermostatMode":"off"}`, "ERROR", "functionNotSupported", ""},
		{blind, "OpenClose", `{"openPercent":140}`, "ERROR", "valueOutOfRange", ""},
		{readOnly, "OnOff", `{"on":true}`, "ERROR", "deviceNotFound", ""},
		{towel, "OnOff", `{"on":true}`, "ERROR", "deviceNotFound", ""},
		{smoke, "OnOff", `{"on":false}`, "ERROR", "deviceNotFound", ""},
	} {
		p, _ := e.intent(t, access, "EXECUTE", `{"commands":[{"devices":[{"id":"`+c.device+`"}],"execution":[{"command":"action.devices.commands.`+c.command+`","params":`+c.params+`}]}]}`)
		r := p["commands"].([]any)[0].(map[string]any)
		code, _ := r["errorCode"].(string)
		sent := ""
		select {
		case sent = <-e.sent:
		default:
		}
		if r["status"] != c.status || code != c.code || sent != c.sent {
			t.Errorf("%s %s: %v, sent %q", c.command, c.params, r, sent)
		}
	}
}

func TestSiri(t *testing.T) {
	e := setup(t)
	if res, _ := e.signIn(t, e.web, e.ts.URL+"/siri"); res.StatusCode != http.StatusSeeOther {
		t.Fatalf("sign-in: %d", res.StatusCode)
	}
	_, page := do(t, e.web, "GET", e.ts.URL+"/siri", nil, "")
	token := formToken.FindStringSubmatch(page)[1]
	keys := func(doWhat, token string) (int, string) {
		res, body := do(t, e.web, "POST", e.ts.URL+"/siri/keys", form, url.Values{"form": {token}, "do": {doWhat}}.Encode())
		return res.StatusCode, body
	}
	if status, _ := keys("create", "forged"); status != http.StatusForbidden {
		t.Fatalf("forged form: %d", status)
	}
	_, page = keys("create", token)
	key := regexp.MustCompile(`<code>([\w-]{43})</code>`).FindStringSubmatch(page)[1]
	call := func(key, tool, body string) (int, string) {
		res, text := do(t, e.ts.Client(), "POST", e.ts.URL+"/siri/"+tool, map[string]string{"Authorization": "Bearer " + key}, body)
		return res.StatusCode, text
	}
	if status, text := call(key, "lights", `{"target":"all","action":"off"}`); status != 200 || text != "Done: Living light.\n" || <-e.sent != "10000000-0000-0001 changeTo/778" {
		t.Errorf("lights off: %d %s", status, text)
	}
	for _, c := range []struct {
		key, tool, body string
		status          int
	}{
		{"wrong", "lights", `{"target":"all","action":"off"}`, 401},
		{key, "lights", `{"target":"all","action":"off","extra":1}`, 400},
		{key, "lights", `{"target":"bedroom.light","action":"on"}`, 422},
		{key, "device", `{"device":"house.smoke","action":"off"}`, 422},
		{key, "device", `{"device":"fan","action":"select","option":"0"}`, 422},
		{key, "other", `{}`, 404},
	} {
		if status, text := call(c.key, c.tool, c.body); status != c.status {
			t.Errorf("%s %s: %d %s", c.tool, c.body, status, text)
		}
	}
	if len(e.sent) != 0 {
		t.Errorf("a refused command was sent: %s", <-e.sent)
	}
	// a Siri key does not open the Google side
	if _, status := e.intent(t, key, "SYNC", ""); status != http.StatusUnauthorized {
		t.Errorf("siri key accepted by the fulfillment: %d", status)
	}
	if status, _ := keys("revoke", token); status != 200 {
		t.Fatalf("revoke: %d", status)
	}
	if status, _ := call(key, "lights", `{"target":"all","action":"off"}`); status != 401 {
		t.Errorf("revoked key works: %d", status)
	}
}

func (e *env) execute(t *testing.T, access, commands string) []any {
	t.Helper()
	p, status := e.intent(t, access, "EXECUTE", `{"commands":[`+commands+`]}`)
	if status != http.StatusOK {
		t.Fatalf("execute: %d", status)
	}
	return p["commands"].([]any)
}

func command(device string, execution ...string) string {
	return `{"devices":[{"id":"` + device + `"}],"execution":[` + strings.Join(execution, ",") + `]}`
}

func exec(name, params string) string {
	return `{"command":"action.devices.commands.` + name + `","params":` + params + `}`
}

func TestSetTheHeatTo(t *testing.T) {
	e := setup(t)
	access, _ := e.link(t)
	r := e.execute(t, access, command(climate,
		exec("ThermostatSetMode", `{"thermostatMode":"heat"}`),
		exec("ThermostatTemperatureSetpoint", `{"thermostatTemperatureSetpoint":21}`)))[0].(map[string]any)
	states, _ := r["states"].(map[string]any)
	if r["status"] != "SUCCESS" || states["thermostatTemperatureSetpoint"] != 21.0 {
		t.Fatalf("%v", r)
	}
	if sent := <-e.sent; !strings.HasPrefix(sent, "30000000-0000-0001 override/") {
		t.Fatalf("sent %q", sent)
	}
}

func TestMovingBlindReportsItsTarget(t *testing.T) {
	e := setup(t)
	access, _ := e.link(t)
	r := e.execute(t, access, command(blind, exec("OpenClose", `{"openPercent":0}`)))[0].(map[string]any)
	states, _ := r["states"].(map[string]any)
	if states["openPercent"] != 75.0 || states["targetOpenPercent"] != 0.0 || states["isRunning"] != true {
		t.Fatalf("%v", r)
	}
}

func TestCommandsOfOneDeviceKeepTheirOrder(t *testing.T) {
	e := setup(t)
	access, _ := e.link(t)
	r := e.execute(t, access, command(blind, exec("OpenClose", `{"openPercent":40}`))+","+
		command(light, exec("OnOff", `{"on":false}`))+","+
		command(blind, exec("RotateAbsolute", `{"rotationPercent":100}`)))
	if len(r) != 2 {
		t.Fatalf("%v", r)
	}
	var blinds []string
	for range 3 {
		if sent := <-e.sent; strings.HasPrefix(sent, blind[:18]) {
			blinds = append(blinds, sent[19:])
		}
	}
	if strings.Join(blinds, " ") != "manualPosition/60 manualLamelle/0" {
		t.Fatalf("order %v", blinds)
	}
}

func (e *env) siriKey(t *testing.T) (key, formValue string) {
	t.Helper()
	e.signIn(t, e.web, e.ts.URL+"/siri")
	_, page := do(t, e.web, "GET", e.ts.URL+"/siri", nil, "")
	formValue = formToken.FindStringSubmatch(page)[1]
	_, page = do(t, e.web, "POST", e.ts.URL+"/siri/keys", form, url.Values{"form": {formValue}, "do": {"create"}}.Encode())
	return regexp.MustCompile(`<code>([\w-]{43})</code>`).FindStringSubmatch(page)[1], formValue
}

func (e *env) lightsOff(t *testing.T, key string) (int, string) {
	t.Helper()
	res, text := do(t, e.ts.Client(), "POST", e.ts.URL+"/siri/lights", map[string]string{"Authorization": "Bearer " + key}, `{"target":"all","action":"off"}`)
	return res.StatusCode, text
}

func TestUnconfirmedIsNotDone(t *testing.T) {
	e := setup(t)
	access, _ := e.link(t)
	key, _ := e.siriKey(t)
	e.quiet.Store(true)
	r := e.execute(t, access, command(light, exec("OnOff", `{"on":false}`)))[0].(map[string]any)
	if r["status"] != "PENDING" || r["states"] != nil {
		t.Errorf("google: %v", r)
	}
	if status, text := e.lightsOff(t, key); status != http.StatusOK || !strings.Contains(text, "not confirmed") {
		t.Errorf("siri: %d %s", status, text)
	}
}

func TestDisconnectedHome(t *testing.T) {
	e := setup(t)
	access, _ := e.link(t)
	key, _ := e.siriKey(t)
	e.intent(t, access, "SYNC", "") // the map is loaded
	e.ms.DropConnections()
	e.ms.Close()
	deadline := time.Now().Add(5 * time.Second)
	status, text := 0, ""
	for status != http.StatusServiceUnavailable && time.Now().Before(deadline) {
		status, text = e.lightsOff(t, key)
	}
	if status != http.StatusServiceUnavailable || !strings.HasPrefix(text, "Not done") {
		t.Fatalf("siri: %d %s", status, text)
	}
	start := time.Now()
	r := e.execute(t, access, command(light, exec("OnOff", `{"on":false}`)))[0].(map[string]any)
	if r["status"] != "OFFLINE" || time.Since(start) > 6*time.Second {
		t.Fatalf("google: %v after %s", r, time.Since(start))
	}
}

func TestStopWaitsForRunningWrites(t *testing.T) {
	e := setup(t)
	access, _ := e.link(t)
	e.intent(t, access, "SYNC", "")
	e.slow.Store(true)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stopped := make(chan struct{})
	go func() { _ = e.as.Run(ctx); close(stopped) }()
	answered := make(chan struct{})
	go func() {
		defer close(answered)
		req, _ := http.NewRequestWithContext(context.Background(), http.MethodPost, e.ts.URL+"/google/fulfillment",
			strings.NewReader(`{"inputs":[{"intent":"action.devices.EXECUTE","payload":{"commands":[`+command(light, exec("OnOff", `{"on":false}`))+`]}}]}`))
		req.Header.Set("Authorization", "Bearer "+access)
		if res, err := e.ts.Client().Do(req); err == nil {
			res.Body.Close()
		}
	}()
	<-e.sent // the write runs
	cancel()
	select {
	case <-stopped:
		t.Fatal("stopped while a write was running")
	case <-time.After(300 * time.Millisecond):
	}
	<-stopped
	<-answered
}

func TestUnlinkAndRemovedAddress(t *testing.T) {
	e := setup(t)
	access, refresh := e.link(t)
	key, formValue := e.siriKey(t)
	res, _ := do(t, e.web, "POST", e.ts.URL+"/siri/keys", form, url.Values{"form": {formValue}, "do": {"unlink"}}.Encode())
	if res.StatusCode != http.StatusOK {
		t.Fatalf("unlink: %d", res.StatusCode)
	}
	if _, status := e.intent(t, access, "SYNC", ""); status != http.StatusUnauthorized {
		t.Errorf("access token works after unlinking: %d", status)
	}
	if _, status := e.token(t, url.Values{"grant_type": {"refresh_token"}, "refresh_token": {refresh}}); status != http.StatusBadRequest {
		t.Errorf("refresh token works after unlinking: %d", status)
	}
	if status, _ := e.lightsOff(t, key); status != http.StatusOK {
		t.Errorf("unlinking Google Home ended the Siri key: %d", status)
	}

	// restarting without the address deletes its tokens
	p := filepath.Join(e.dir, "assist.yaml")
	b, _ := os.ReadFile(p)
	if err := os.WriteFile(p, bytes.Replace(b, []byte("Owner@gmail.com, "), nil, 1), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := assist.LoadConfig(p)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := assist.New(cfg, nil, e.dir, slog.New(slog.DiscardHandler), assist.Options{}); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(filepath.Join(e.dir, "grants.json")); string(b) != "{}" {
		t.Errorf("grants of a removed address are kept: %s", b)
	}
}

func TestStrangersCannotBlockTheSignIn(t *testing.T) {
	e := setup(t)
	stranger := e.browser()
	for range 1500 {
		if res, _ := do(t, stranger, "GET", e.ts.URL+"/siri", nil, ""); res.StatusCode != http.StatusSeeOther {
			t.Fatalf("%d", res.StatusCode)
		}
	}
	e.siriKey(t)
	long := authorizeURL(e, "home-id", redirect) + strings.Repeat("x", 5000)
	if res, _ := do(t, e.web, "GET", strings.Replace(long, "response_type=code", "", 1), nil, ""); res.StatusCode != http.StatusBadRequest {
		t.Errorf("an oversized request: %d", res.StatusCode)
	}
}
