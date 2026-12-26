package assist

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/vsem-azamat/loxone-mcp/internal/server"
)

// siriPage shows a signed-in person their keys.
func (s *Server) siriPage(w http.ResponseWriter, r *http.Request) {
	l, ok := s.session(r)
	if !ok || l.link != nil {
		s.startSignIn(w, r, nil)
		return
	}
	s.showKeys(w, l, "")
}

func (s *Server) showKeys(w http.ResponseWriter, l session, key string) {
	s.page(w, http.StatusOK, "siri", map[string]any{
		"Email": l.email, "Form": l.form, "Key": key, "URL": s.cfg.PublicURL, "Count": s.grants.count(grantSiri, l.email),
		"Links": s.grants.count(grantRefresh, l.email),
	})
}

// siriKeys creates a key, revokes all keys or unlinks Google Home for the signed-in person.
func (s *Server) siriKeys(w http.ResponseWriter, r *http.Request) {
	l, ok := s.formSession(w, r)
	if !ok {
		return
	}
	key := ""
	n := 1
	var err error
	do := r.PostFormValue("do")
	switch do {
	case "create":
		if s.grants.count(grantSiri, l.email) >= maxSiriKeys {
			s.errorPage(w, http.StatusConflict, "You have too many keys. Revoke them first.")
			return
		}
		key, err = s.grants.issue(grantSiri, l.email, 0)
	case "revoke":
		n, err = s.grants.revoke(l.email, grantSiri)
	case "unlink":
		n, err = s.grants.revoke(l.email, grantAccess, grantRefresh)
	default:
		s.errorPage(w, http.StatusBadRequest, "Unknown request.")
		return
	}
	if err != nil {
		s.log.Error("siri keys not changed", "err", err.Error())
		s.errorPage(w, http.StatusInternalServerError, "The keys could not be saved.")
		return
	}
	s.log.Info("keys changed", "do", do, "email", l.email, "count", n)
	s.showKeys(w, l, key)
}

// siriCommand runs one command of a shortcut: the input of the write tool of the same name, as
// JSON. The answer is one plain sentence, which a shortcut can show or speak.
func (s *Server) siriCommand(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	email, ok := s.bearer(r, grantSiri)
	if !ok {
		w.WriteHeader(http.StatusUnauthorized)
		fmt.Fprintln(w, "This shortcut's key is not valid. Create a new one at "+s.cfg.PublicURL+"/siri.")
		return
	}
	client := "siri:" + email
	var out *server.Outcome
	var run func(ctx context.Context) error
	var err error
	switch r.PathValue("tool") {
	case "lights":
		var in server.LightsInput
		err = decode(r.Body, &in)
		run = func(ctx context.Context) (err error) { out, err = s.home.SetLights(ctx, client, in); return }
	case "blinds":
		var in server.BlindsInput
		err = decode(r.Body, &in)
		run = func(ctx context.Context) (err error) { out, err = s.home.SetBlinds(ctx, client, in); return }
	case "climate":
		var in server.ClimateInput
		err = decode(r.Body, &in)
		run = func(ctx context.Context) (err error) { out, err = s.home.SetClimate(ctx, client, in); return }
	case "device":
		var in server.DeviceInput
		err = decode(r.Body, &in)
		run = func(ctx context.Context) (err error) { out, err = s.home.SetDevice(ctx, client, in); return }
	default:
		w.WriteHeader(http.StatusNotFound)
		fmt.Fprintln(w, "Unknown command: use lights, blinds, climate or device.")
		return
	}
	if err != nil {
		w.WriteHeader(http.StatusBadRequest)
		fmt.Fprintln(w, "The shortcut's request body is not right: "+err.Error())
		return
	}
	if !s.home.Connected() {
		w.WriteHeader(http.StatusServiceUnavailable)
		fmt.Fprintln(w, "Not done: the home is not connected right now.")
		return
	}
	done, err := s.inTime(r.Context(), run)
	switch {
	case !done:
		fmt.Fprintln(w, notConfirmed)
	case err != nil:
		w.WriteHeader(http.StatusUnprocessableEntity)
		fmt.Fprintln(w, "Not done: "+err.Error())
	default:
		if failed := failures(out); failed != "" {
			w.WriteHeader(http.StatusBadGateway)
			fmt.Fprintln(w, "Not done: "+failed)
			return
		}
		if !confirmed(out) {
			fmt.Fprintln(w, notConfirmed)
			return
		}
		fmt.Fprintln(w, "Done: "+names(out)+".")
	}
}

const notConfirmed = "The home has not confirmed it yet; check in a moment."

// confirmed reports whether the home published the new state of every device it was sent for.
func confirmed(o *server.Outcome) bool {
	for _, r := range o.Results {
		if r.Confirmed != nil && !*r.Confirmed {
			return false
		}
	}
	return true
}

func decode(r io.Reader, v any) error {
	dec := json.NewDecoder(r)
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return err
	}
	if dec.More() {
		return errors.New("more than one JSON value")
	}
	return nil
}

func failures(o *server.Outcome) string {
	var msgs []string
	for _, r := range o.Results {
		if !r.OK {
			msgs = append(msgs, r.Name+": "+r.Error)
		}
	}
	return strings.Join(msgs, "; ")
}

func names(o *server.Outcome) string {
	n := make([]string, len(o.Results))
	for i, r := range o.Results {
		n[i] = r.Name
	}
	return strings.Join(n, ", ")
}
