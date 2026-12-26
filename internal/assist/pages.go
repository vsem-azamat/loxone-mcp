package assist

import (
	"bytes"
	"html/template"
	"net/http"
)

var pages = template.Must(template.New("").Parse(`
{{define "head"}}<!doctype html><html lang="en"><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1"><title>Loxone home</title>
<style>:root{color-scheme:light dark}body{font:17px/1.5 system-ui,sans-serif;max-width:34rem;margin:2rem auto;padding:0 1rem}button{font:inherit;padding:.6rem 1.2rem;margin:.3rem .5rem .3rem 0}code{display:block;padding:.7rem;border:1px solid;overflow-wrap:anywhere;user-select:all}</style>{{end}}
{{define "error"}}{{template "head"}}<h1>Loxone home</h1><p>{{.Message}}</p>{{end}}
{{define "consent"}}{{template "head"}}<h1>Link this home to Google</h1>
<p>Signed in as <b>{{.Email}}</b>.</p>
<p>If you allow it, the Google account that is linking now can see and control this home's lights, blinds, heating and ventilation through Google Home. By linking you authorise Google to control these devices.</p>
<p>Allow it only if you started this in your own Google Home app just now.</p>
<form method="post" action="/oauth/consent"><input type="hidden" name="form" value="{{.Form}}">
<button name="answer" value="allow">Allow and link</button><button name="answer" value="deny">Cancel</button></form>{{end}}
{{define "siri"}}{{template "head"}}<h1>Siri keys</h1>
<p>Signed in as <b>{{.Email}}</b>. Active keys: {{.Count}}. Google Home links: {{.Links}}.</p>
{{if .Key}}<p>Your new key. It is shown only now; put it into your shortcuts and nowhere else:</p><code>{{.Key}}</code>
<h2>A shortcut</h2><ol><li>Shortcuts app: new shortcut, action <b>Get Contents of URL</b>.</li>
<li>URL: <code>{{.URL}}/siri/lights</code></li>
<li>Method <b>POST</b>. Header <b>Authorization</b>: <code>Bearer {{.Key}}</code></li>
<li>Request body JSON, text fields: <b>target</b> = all, <b>action</b> = off.</li>
<li>Name it as you will say it, for example "Lights off".</li></ol>
<p>Other addresses: /siri/blinds, /siri/climate, /siri/device.</p>{{end}}
<form method="post" action="/siri/keys"><input type="hidden" name="form" value="{{.Form}}">
<button name="do" value="create">Create a key</button>{{if .Count}}<button name="do" value="revoke">Revoke all my keys</button>{{end}}{{if .Links}}<button name="do" value="unlink">Unlink Google Home</button>{{end}}</form>{{end}}
`))

func (s *Server) page(w http.ResponseWriter, status int, name string, data map[string]any) {
	var b bytes.Buffer
	if err := pages.ExecuteTemplate(&b, name, data); err != nil {
		s.log.Error("page not rendered", "page", name, "err", err.Error())
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	_, _ = w.Write(b.Bytes())
}

func (s *Server) errorPage(w http.ResponseWriter, status int, message string) {
	s.page(w, status, "error", map[string]any{"Message": message})
}
