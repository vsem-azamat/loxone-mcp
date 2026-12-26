package home

import "math"

// Reading is the current state of a device in typed form; a nil field is not known or does not
// apply to the device.
type Reading struct {
	On           *bool
	Closed       *float64 // blinds: percent, 0 = open
	Slats        *float64 // blinds: percent, 0 = horizontal
	ClosedTarget *float64 // blinds: where a moving blind goes, percent
	Moving       bool
	Room         *float64 // climate, °C
	Target       *float64 // climate, °C
	Humidity     *float64
	Direction    string // climate: heating, cooling or ""
	Option       *int   // the selected output of an option device, 0 = all off
}

// Read returns the current state of a device.
func (s States) Read(d *Device) Reading {
	var r Reading
	number := func(name string, scale float64) *float64 {
		v, ok := s.num(d, name)
		if !ok || !finite(v) {
			return nil
		}
		v = round1(v * scale)
		return &v
	}
	switch d.Kind {
	case KindLight:
		if _, known := s.text(d, "activeMoods"); known {
			on := lightOn(s.activeMoods(d))
			r.On = &on
		}
	case KindSwitch:
		if on, known := s.flag(d, "active"); known {
			r.On = &on
		}
	case KindBlind:
		r.Closed, r.ClosedTarget = number("position", 100), number("targetPosition", 100)
		if d.HasSlats() {
			r.Slats = number("shadePosition", 100)
		}
		up, _ := s.flag(d, "up")
		down, _ := s.flag(d, "down")
		r.Moving = up || down
	case KindClimate:
		r.Room, r.Target = number("tempActual", 1), number("tempTarget", 1)
		// 0 means the sensor is not connected
		if h := number("humidityActual", 1); h != nil && *h > 0 {
			r.Humidity = h
		}
		r.Direction = s.direction(d)
	case KindOption:
		if v, known := s.num(d, "activeOutput"); known {
			id := int(math.Round(v))
			r.Option = &id
		}
	}
	return r
}

// HasSlats reports whether a blind has slats that turn.
func (d *Device) HasSlats() bool { return d.Kind == KindBlind && d.animation == 0 }

// AllowedOptions lists the outputs of an option device that may be selected, without "all off".
func (d *Device) AllowedOptions() []Option {
	out := make([]Option, 0, len(d.options))
	for _, o := range d.options {
		if !d.denied[o.ID] {
			out = append(out, o)
		}
	}
	return out
}
