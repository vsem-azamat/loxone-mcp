package assist

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"strconv"
	"sync"

	"github.com/vsem-azamat/loxone-mcp/internal/home"
	"github.com/vsem-azamat/loxone-mcp/internal/server"
)

const (
	traitPrefix   = "action.devices.traits."
	typePrefix    = "action.devices.types."
	commandPrefix = "action.devices.commands."

	maxExecutions = 200 // devices × commands in one request
)

type googleRequest struct {
	RequestID string `json:"requestId"`
	Inputs    []struct {
		Intent  string `json:"intent"`
		Payload struct {
			Devices  []googleDevice `json:"devices"`
			Commands []struct {
				Devices   []googleDevice    `json:"devices"`
				Execution []googleExecution `json:"execution"`
			} `json:"commands"`
		} `json:"payload"`
	} `json:"inputs"`
}

type googleDevice struct {
	ID string `json:"id"`
}

type googleExecution struct {
	Command string       `json:"command"`
	Params  googleParams `json:"params"`
}

type googleParams struct {
	On                  *bool    `json:"on"`
	Start               *bool    `json:"start"`
	OpenPercent         *float64 `json:"openPercent"`
	OpenRelativePercent *float64 `json:"openRelativePercent"`
	RotationPercent     *float64 `json:"rotationPercent"`
	Setpoint            *float64 `json:"thermostatTemperatureSetpoint"`
	ThermostatMode      string   `json:"thermostatMode"`
	FanSpeed            string   `json:"fanSpeed"`
}

// googleError is an error with a code Google Home has words for.
type googleError string

func (e googleError) Error() string { return string(e) }

const (
	errOffline      = googleError("deviceOffline")
	errNotFound     = googleError("deviceNotFound")
	errRange        = googleError("valueOutOfRange")
	errUnsupported  = googleError("functionNotSupported")
	errNotAvailable = googleError("actionNotAvailable")
	errTooMany      = googleError("hardError")
)

// errPending is a command the Miniserver took but has not confirmed.
var errPending = errors.New("not confirmed yet")

// fulfillment answers Google's intents: which devices there are, their state, and commands.
func (s *Server) fulfillment(w http.ResponseWriter, r *http.Request) {
	email, ok := s.bearer(r, grantAccess)
	if !ok {
		w.Header().Set("WWW-Authenticate", `Bearer error="invalid_token"`)
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "invalid_token"})
		return
	}
	ctx := r.Context()
	var req googleRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || len(req.Inputs) != 1 {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	in := req.Inputs[0]
	if in.Intent == "action.devices.DISCONNECT" {
		if _, err := s.grants.revoke(email, grantAccess, grantRefresh); err != nil {
			s.log.Error("google home not unlinked", "err", err.Error())
			http.Error(w, "internal error", http.StatusInternalServerError)
			return
		}
		s.log.Info("google home unlinked", "email", email)
		writeJSON(w, http.StatusOK, map[string]any{})
		return
	}
	answer := func(payload map[string]any) {
		writeJSON(w, http.StatusOK, map[string]any{"requestId": req.RequestID, "payload": payload})
	}
	vctx, cancel := context.WithTimeout(ctx, answerWithin)
	defer cancel()
	st, err := s.home.View(vctx) // the last known map when the home is not connected
	if err != nil {
		answer(map[string]any{"errorCode": string(errOffline), "status": "ERROR"})
		return
	}
	switch in.Intent {
	case "action.devices.SYNC":
		devices := []map[string]any{}
		for _, d := range st.Map.Visible() {
			if offered(d) {
				devices = append(devices, describe(d))
			}
		}
		s.log.Info("google home sync", "email", email, "devices", len(devices))
		answer(map[string]any{"agentUserId": hashToken("google-home:" + email)[:32], "devices": devices})
	case "action.devices.QUERY":
		states := map[string]any{}
		for _, q := range in.Payload.Devices {
			states[q.ID] = s.query(st, q.ID)
		}
		answer(map[string]any{"devices": states})
	case "action.devices.EXECUTE":
		// one device's commands run in order, different devices at the same time
		var ids []string
		jobs := map[string][]googleExecution{}
		total := 0
		for _, c := range in.Payload.Commands {
			for _, d := range c.Devices {
				if _, seen := jobs[d.ID]; !seen {
					ids = append(ids, d.ID)
				}
				jobs[d.ID] = append(jobs[d.ID], c.Execution...)
				total += max(1, len(c.Execution))
			}
		}
		if total > maxExecutions {
			answer(map[string]any{"errorCode": string(errTooMany), "status": "ERROR"})
			return
		}
		results := make([]map[string]any, len(ids))
		var wg sync.WaitGroup
		for i, id := range ids {
			wg.Go(func() { results[i] = s.executeGoogle(ctx, st, email, id, jobs[id]) })
		}
		wg.Wait()
		answer(map[string]any{"commands": results})
	default:
		answer(map[string]any{"errorCode": string(errUnsupported), "status": "ERROR"})
	}
}

// offered reports whether Google Home gets the device: one that agents may change too, of a kind
// it can show.
func offered(d *home.Device) bool {
	return d.GoogleHome && d.Writable() == nil && deviceType(d) != ""
}

func deviceType(d *home.Device) string {
	switch d.Kind {
	case home.KindLight:
		return "LIGHT"
	case home.KindBlind:
		return "BLINDS"
	case home.KindClimate:
		return "THERMOSTAT"
	case home.KindSwitch:
		return "SWITCH"
	case home.KindOption:
		if d.HasTag("ventilation") && len(d.AllowedOptions()) > 0 {
			return "FAN"
		}
	}
	return ""
}

// describe is a device in the answer to SYNC.
func describe(d *home.Device) map[string]any {
	var traits []string
	attributes := map[string]any{}
	switch d.Kind {
	case home.KindBlind:
		// StartStop lets "stop the blind" work while it moves
		traits = []string{"OpenClose", "StartStop"}
		if d.HasSlats() {
			traits = append(traits, "Rotation")
			attributes["supportsDegrees"], attributes["supportsPercent"] = false, true
		}
	case home.KindClimate:
		traits = []string{"TemperatureSetting"}
		lo, hi := d.TempRange()
		attributes["availableThermostatModes"] = []string{"heat", "cool"}
		attributes["thermostatTemperatureRange"] = map[string]any{"minThresholdCelsius": lo, "maxThresholdCelsius": hi}
		attributes["thermostatTemperatureUnit"] = "C"
	case home.KindOption:
		traits = []string{"FanSpeed"}
		speeds := []map[string]any{}
		for _, o := range d.AllowedOptions() {
			names := []string{o.Name}
			if o.SourceName != "" && o.SourceName != o.Name {
				names = append(names, o.SourceName)
			}
			speeds = append(speeds, map[string]any{
				"speed_name":   strconv.Itoa(o.ID),
				"speed_values": []map[string]any{{"speed_synonym": names, "lang": "en"}},
			})
		}
		attributes["availableFanSpeeds"] = map[string]any{"speeds": speeds, "ordered": true}
	default:
		traits = []string{"OnOff"}
	}
	for i, t := range traits {
		traits[i] = traitPrefix + t
	}
	name := map[string]any{"name": d.Name}
	if len(d.Aliases) > 0 {
		name["nicknames"] = d.Aliases
	}
	out := map[string]any{
		"id": d.UUID, "type": typePrefix + deviceType(d), "traits": traits, "name": name,
		"willReportState": false, "attributes": attributes,
		"deviceInfo": map[string]any{"manufacturer": "Loxone", "model": d.Type},
	}
	if !d.Room.Hidden && d.Room.UUID != "" {
		out["roomHint"] = d.Room.Name
	}
	return out
}

func find(st home.States, id string) *home.Device {
	d := st.Map.Device(id)
	if d == nil || d.Safety == home.SafetyHidden || d.Room.Hidden || !offered(d) {
		return nil
	}
	return d
}

// query is a device's state in the answer to QUERY.
func (s *Server) query(st home.States, id string) map[string]any {
	d := find(st, id)
	if d == nil {
		return map[string]any{"online": false, "status": "ERROR", "errorCode": string(errNotFound)}
	}
	states, known := googleStates(st, d)
	if !known || !s.home.Connected() {
		return map[string]any{"online": false, "status": "OFFLINE"}
	}
	states["status"] = "SUCCESS"
	return states
}

// googleStates returns the trait states of a device; known is false when a required one is
// missing.
func googleStates(st home.States, d *home.Device) (states map[string]any, known bool) {
	r := st.Read(d)
	out := map[string]any{"online": true}
	switch d.Kind {
	case home.KindBlind:
		if r.Closed == nil {
			return nil, false
		}
		out["openPercent"] = math.Round(100 - *r.Closed)
		out["isRunning"] = r.Moving
		if r.Moving && r.ClosedTarget != nil {
			out["targetOpenPercent"] = math.Round(100 - *r.ClosedTarget)
		}
		if r.Slats != nil {
			out["rotationPercent"] = math.Round(100 - *r.Slats)
		}
	case home.KindClimate:
		if r.Room == nil || r.Target == nil {
			return nil, false
		}
		out["thermostatMode"] = thermostatMode(r)
		out["thermostatTemperatureAmbient"] = *r.Room
		out["thermostatTemperatureSetpoint"] = *r.Target
		if r.Humidity != nil {
			out["thermostatHumidityAmbient"] = math.Round(*r.Humidity)
		}
	case home.KindOption:
		if r.Option == nil {
			return nil, false
		}
		// off, or a speed that is not offered, has no name in Google's list
		for _, o := range d.AllowedOptions() {
			if o.ID == *r.Option {
				out["currentFanSpeedSetting"] = strconv.Itoa(o.ID)
			}
		}
	default:
		if r.On == nil {
			return nil, false
		}
		out["on"] = *r.On
	}
	return out, true
}

func thermostatMode(r home.Reading) string {
	if r.Direction == "cooling" {
		return "cool"
	}
	return "heat"
}

// executeGoogle runs the commands for one device in order and returns its result.
func (s *Server) executeGoogle(ctx context.Context, st home.States, email, id string, execution []googleExecution) map[string]any {
	out := map[string]any{"ids": []string{id}}
	fail := func(err error) map[string]any {
		var code googleError
		if !errors.As(err, &code) {
			code = errNotAvailable
		}
		if code == errOffline {
			out["status"] = "OFFLINE"
			return out
		}
		out["status"], out["errorCode"] = "ERROR", string(code)
		return out
	}
	d := find(st, id)
	if d == nil {
		return fail(errNotFound)
	}
	if !s.home.Connected() {
		return fail(errOffline)
	}
	done, err := s.inTime(ctx, func(ctx context.Context) error {
		var pending error
		for _, e := range execution {
			err := s.runGoogle(ctx, st, "google-home:"+email, d, e)
			if errors.Is(err, errPending) {
				pending = err
				continue
			}
			if err != nil {
				return err
			}
		}
		return pending
	})
	if err != nil && !errors.Is(err, errPending) {
		return fail(err)
	}
	if !done || err != nil {
		out["status"] = "PENDING"
		return out
	}
	out["status"] = "SUCCESS"
	if states, known := googleStates(st, d); known {
		out["states"] = states
	}
	return out
}

// runGoogle translates one command into the input of a write tool. The write path checks it like
// any other caller's.
func (s *Server) runGoogle(ctx context.Context, st home.States, client string, d *home.Device, e googleExecution) error {
	p := e.Params
	onOff := func(on bool) string {
		if on {
			return "on"
		}
		return "off"
	}
	blind := func(in server.BlindsInput) error {
		in.Target = d.ID
		return result(s.home.SetBlinds(ctx, client, in))
	}
	open := func(percent float64) error {
		switch closed := math.Round(100 - percent); {
		case percent < 0 || percent > 100:
			return errRange
		case closed == 0:
			return blind(server.BlindsInput{Action: "open"})
		case closed == 100:
			return blind(server.BlindsInput{Action: "close"})
		default:
			return blind(server.BlindsInput{Action: "position", Position: &closed})
		}
	}
	command := e.Command
	if len(command) > len(commandPrefix) && command[:len(commandPrefix)] == commandPrefix {
		command = command[len(commandPrefix):]
	}
	switch {
	case command == "OnOff" && d.Kind == home.KindLight && p.On != nil:
		return result(s.home.SetLights(ctx, client, server.LightsInput{Target: d.ID, Action: onOff(*p.On)}))
	case command == "OnOff" && d.Kind == home.KindSwitch && p.On != nil:
		return result(s.home.SetDevice(ctx, client, server.DeviceInput{Device: d.ID, Action: onOff(*p.On)}))
	case command == "OpenClose" && d.Kind == home.KindBlind && p.OpenPercent != nil:
		return open(*p.OpenPercent)
	case command == "OpenCloseRelative" && d.Kind == home.KindBlind && p.OpenRelativePercent != nil:
		closed := st.Read(d).Closed
		if closed == nil {
			return errNotAvailable
		}
		return open(min(100, max(0, 100-*closed+*p.OpenRelativePercent)))
	case command == "RotateAbsolute" && d.HasSlats() && p.RotationPercent != nil:
		slats := math.Round(100 - *p.RotationPercent)
		if slats < 0 || slats > 100 {
			return errRange
		}
		return blind(server.BlindsInput{Action: "slats", Slats: &slats})
	case command == "StartStop" && d.Kind == home.KindBlind && p.Start != nil && !*p.Start:
		return blind(server.BlindsInput{Action: "stop"})
	case command == "ThermostatTemperatureSetpoint" && d.Kind == home.KindClimate && p.Setpoint != nil:
		if lo, hi := d.TempRange(); *p.Setpoint < lo || *p.Setpoint > hi {
			return errRange
		}
		return result(s.home.SetClimate(ctx, client, server.ClimateInput{Target: d.ID, Action: "temperature", Temperature: p.Setpoint}))
	case command == "ThermostatSetMode" && d.Kind == home.KindClimate && p.ThermostatMode == thermostatMode(st.Read(d)):
		return nil // "set the heat to 21" sends the mode first; the controller chooses it itself
	case command == "SetFanSpeed" && d.Kind == home.KindOption && p.FanSpeed != "":
		return result(s.home.SetDevice(ctx, client, server.DeviceInput{Device: d.ID, Action: "select", Option: p.FanSpeed}))
	default:
		return errUnsupported
	}
}

func result(o *server.Outcome, err error) error {
	if err != nil {
		return err
	}
	if msg := failures(o); msg != "" {
		return errors.New(msg)
	}
	if !confirmed(o) {
		return errPending
	}
	return nil
}
