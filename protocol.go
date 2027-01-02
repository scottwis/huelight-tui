package main

import "fmt"

// What a picker says to the state machine and what it gets back. In the
// terminal picker both sides are one process; the shapes are JSON-ready
// for when they are not.

// Command is one line from a picker. Fields other than Cmd are read only
// by the commands that take them.
type Command struct {
	Cmd        string  `json:"cmd"`
	ID         int     `json:"id,omitempty"`         // get: echoed as the answer's reply, to tell it from a broadcast
	H          float64 `json:"h,omitempty"`          // hsl
	S          float64 `json:"s,omitempty"`          // hsl
	L          float64 `json:"l,omitempty"`          // hsl
	Brightness int     `json:"brightness,omitempty"` // brightness: the level, 1-100
	On         bool    `json:"on,omitempty"`         // power
	Slot       int     `json:"slot,omitempty"`       // preset, store, clear, move, key
	To         int     `json:"to,omitempty"`         // move
	Key        string  `json:"key,omitempty"`        // key; "" clears
	Room       string  `json:"room,omitempty"`       // room
}

// The commands. hsl and brightness set values; how a key press or a wheel
// click maps to a value is the picker's business. begin and end bracket a
// drag, so its edits are one undo step however long it pauses; edits
// outside a bracket close their step once they stop for a moment.
// reconnect reopens the bridge after pairing.
const (
	cmdHsl        = "hsl"
	cmdBrightness = "brightness"
	cmdPower      = "power"
	cmdPreset     = "preset"
	cmdStore      = "store"
	cmdClear      = "clear"
	cmdMove       = "move"
	cmdKey        = "key"
	cmdUndo       = "undo"
	cmdRedo       = "redo"
	cmdRoom       = "room"
	cmdBegin      = "begin"
	cmdEnd        = "end"
	cmdReconnect  = "reconnect"
)

// State is what a picker draws. Presets has the default preset in slot 0,
// carrying the default key, so a picker needs to know nothing about it.
type State struct {
	Room        string    `json:"room"`
	Rooms       []string  `json:"rooms"`
	Hue         float64   `json:"hue"`
	Sat         float64   `json:"sat"`
	Light       float64   `json:"light"`
	White       bool      `json:"white"` // the colour is the default preset's temperature
	Brightness  int       `json:"brightness"`
	On          bool      `json:"on"`
	Presets     []*Preset `json:"presets"`
	Selected    int       `json:"selected"` // the slot whose preset shows; -1 for none
	CanUndo     bool      `json:"canUndo"`
	CanRedo     bool      `json:"canRedo"`
	Reading     bool      `json:"reading"`     // the room's first read is out
	Unreachable bool      `json:"unreachable"` // the bridge did not answer the last read or send
	Status      string    `json:"status"`      // the last error, "" when all is well
	Bridge      string    `json:"bridge"`      // "ok", "unpaired", or why the bridge could not be opened
	Pending     bool      `json:"pending"`     // sends handed to the bridge and not yet answered
}

// Bridge values.
const (
	bridgeOK       = "ok"
	bridgeUnpaired = "unpaired"
)

// state is what the state machine shows now.
func (e *machine) state() State {
	ps := make([]*Preset, len(e.presets))
	for i, p := range e.presets {
		ps[i] = p.clone()
	}
	if len(ps) > 0 {
		d := defaultPreset.clone()
		d.Key = e.defaultKey
		ps[0] = d
	}
	rooms := append([]string(nil), e.rooms...)
	st := State{
		Room: e.room, Rooms: rooms,
		Hue: e.hue, Sat: e.sat, Light: e.light, White: e.white, Brightness: e.brightness, On: e.on,
		Presets: ps, Selected: e.selected(),
		CanUndo: len(e.undoStack) > 0, CanRedo: len(e.redoStack) > 0,
		Reading: e.reading, Unreachable: e.unreachable, Status: e.status,
		Bridge: bridgeOK, Pending: e.pending > 0,
	}
	switch {
	case e.unpaired:
		st.Bridge = bridgeUnpaired
	case e.bridge == nil:
		st.Bridge = e.bridgeErr
	}
	return st
}

// presetAt is the preset in a slot of a State, nil for an empty or
// missing one.
func (st State) presetAt(i int) *Preset {
	if i < 0 || i >= len(st.Presets) {
		return nil
	}
	return st.Presets[i]
}

// apply does what a picker asked.
func (e *machine) apply(c Command) error {
	switch c.Cmd {
	case cmdHsl:
		e.slide(func() { e.setHsl(c.H, c.S, c.L) })
	case cmdBrightness:
		e.slide(func() { e.setBrightness(c.Brightness) })
	case cmdPower:
		e.edit(func() { e.setPower(c.On) })
	case cmdPreset:
		e.applyPreset(c.Slot)
	case cmdStore:
		e.storePreset(c.Slot)
	case cmdClear:
		e.clearPreset(c.Slot)
	case cmdMove:
		e.movePreset(c.Slot, c.To)
	case cmdKey:
		e.assignKey(c.Slot, c.Key)
	case cmdUndo:
		e.undo()
	case cmdRedo:
		e.redo()
	case cmdRoom:
		e.setRoom(c.Room)
	case cmdBegin:
		e.held = true
		e.beginEdit()
	case cmdEnd:
		e.held = false
		e.endEdit()
	case cmdReconnect:
		e.connect() // after pairing, with a picker open: read the room now
		e.refresh()
	default:
		return fmt.Errorf("unknown command %q", c.Cmd)
	}
	return nil
}
