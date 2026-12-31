package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
)

// The wire between the daemon and its pickers: newline-delimited JSON over
// a Unix socket. A picker writes one Command per line; the daemon writes
// one State per line, to every connected picker, whenever something
// changed, and to the asker in answer to get and open.

// socketPath is where the daemon listens: in the user's runtime directory,
// so it is per login and only theirs.
func socketPath() string {
	if dir := os.Getenv("XDG_RUNTIME_DIR"); dir != "" {
		return filepath.Join(dir, "huelight.sock")
	}
	return filepath.Join(os.TempDir(), fmt.Sprintf("huelight-%d.sock", os.Getuid()))
}

// Command is one line from a picker. Fields other than Cmd are read only
// by the commands that take them.
type Command struct {
	Cmd        string  `json:"cmd"`
	ID         int     `json:"id,omitempty"`         // get: echoed as the answer's reply, to tell it from a broadcast
	H          float64 `json:"h,omitempty"`          // hsl
	S          float64 `json:"s,omitempty"`          // hsl
	L          float64 `json:"l,omitempty"`          // hsl
	Brightness int     `json:"brightness,omitempty"` // brightness: the level, 1-100
	Field      string  `json:"field,omitempty"`      // nudge: hue, sat, light or brightness
	Delta      float64 `json:"delta,omitempty"`      // nudge: the step; brightness: a step from the showing level instead
	On         bool    `json:"on,omitempty"`         // power
	Slot       int     `json:"slot,omitempty"`       // preset, store, clear, move, key
	To         int     `json:"to,omitempty"`         // move
	Key        string  `json:"key,omitempty"`        // key; "" clears
	Room       string  `json:"room,omitempty"`       // room
}

// The commands. open and close say whether the picker is on screen: the
// daemon reads the room while any is, and answers open with the state.
// get answers with the state. begin and end bracket a drag, so its edits
// are one undo step however long it pauses; edits outside a bracket close
// their step once they stop for a moment. reconnect reopens the bridge
// after pairing.
const (
	cmdOpen       = "open"
	cmdClose      = "close"
	cmdGet        = "get"
	cmdHsl        = "hsl"
	cmdBrightness = "brightness"
	cmdNudge      = "nudge"
	cmdPower      = "power"
	cmdToggle     = "toggle"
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
	Reading     bool      `json:"reading"`         // the room's first read is out
	Unreachable bool      `json:"unreachable"`     // the bridge did not answer the last read or send
	Status      string    `json:"status"`          // the last error, "" when all is well
	Bridge      string    `json:"bridge"`          // "ok", "unpaired", or why the bridge could not be opened
	Version     string    `json:"version"`         // the daemon's
	Reply       int       `json:"reply,omitempty"` // the id of the get this answers; 0 for a broadcast
}

// Fields a nudge can move.
const (
	fieldHue        = "hue"
	fieldSat        = "sat"
	fieldLight      = "light"
	fieldBrightness = "brightness"
)

// Bridge values.
const (
	bridgeOK       = "ok"
	bridgeUnpaired = "unpaired"
)

// state is what the engine shows now.
func (e *engine) state() State {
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
		Bridge: bridgeOK, Version: version,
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

// apply does what a picker asked. open, close and get are the daemon's;
// here they change nothing.
func (e *engine) apply(c Command) error {
	switch c.Cmd {
	case cmdOpen, cmdClose, cmdGet:
	case cmdHsl:
		e.nudged(func() { e.setHsl(c.H, c.S, c.L) })
	case cmdBrightness:
		v := c.Brightness
		if c.Delta != 0 {
			v = e.brightness + int(c.Delta)
		}
		e.nudged(func() { e.setBrightness(v) })
	case cmdNudge:
		var err error
		e.nudged(func() { err = e.nudge(c.Field, c.Delta) })
		return err
	case cmdPower:
		e.edit(func() { e.setPower(c.On) })
	case cmdToggle:
		e.edit(func() { e.setPower(!e.on) })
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

// parseCommand turns a ctl command line into a Command:
//
//	hsl <h> <s> <l>        brightness <1-100>|+<n>|-<n>   power on|off
//	nudge <field> <delta>  toggle                         preset|store|clear <slot>
//	move <from> <to>
//	key <slot> [<key>]     undo | redo                    room <name>
//	begin | end | reconnect | get
func parseCommand(args []string) (Command, error) {
	if len(args) == 0 {
		return Command{}, fmt.Errorf("no command")
	}
	c := Command{Cmd: args[0]}
	rest := args[1:]
	need := func(n int) error {
		if len(rest) != n {
			return fmt.Errorf("%s takes %d argument(s)", c.Cmd, n)
		}
		return nil
	}
	var err error
	switch c.Cmd {
	case cmdHsl:
		if err = need(3); err == nil {
			_, err = fmt.Sscanf(rest[0]+" "+rest[1]+" "+rest[2], "%g %g %g", &c.H, &c.S, &c.L)
		}
	case cmdBrightness:
		if err = need(1); err == nil {
			if rest[0] != "" && (rest[0][0] == '+' || rest[0][0] == '-') {
				_, err = fmt.Sscanf(rest[0], "%g", &c.Delta)
			} else {
				_, err = fmt.Sscanf(rest[0], "%d", &c.Brightness)
			}
		}
	case cmdNudge:
		if err = need(2); err == nil {
			c.Field = rest[0]
			_, err = fmt.Sscanf(rest[1], "%g", &c.Delta)
		}
	case cmdPower:
		if err = need(1); err == nil {
			switch rest[0] {
			case "on":
				c.On = true
			case "off":
			default:
				err = fmt.Errorf("power takes on or off")
			}
		}
	case cmdPreset, cmdStore, cmdClear:
		if err = need(1); err == nil {
			_, err = fmt.Sscanf(rest[0], "%d", &c.Slot)
		}
	case cmdMove:
		if err = need(2); err == nil {
			_, err = fmt.Sscanf(rest[0]+" "+rest[1], "%d %d", &c.Slot, &c.To)
		}
	case cmdKey:
		if len(rest) < 1 || len(rest) > 2 {
			err = fmt.Errorf("key takes a slot and optionally a key")
		} else if _, err = fmt.Sscanf(rest[0], "%d", &c.Slot); err == nil && len(rest) == 2 {
			c.Key = rest[1]
		}
	case cmdRoom:
		if err = need(1); err == nil {
			c.Room = rest[0]
		}
	case cmdToggle, cmdUndo, cmdRedo, cmdBegin, cmdEnd, cmdReconnect, cmdGet, cmdOpen, cmdClose:
		err = need(0)
	default:
		err = fmt.Errorf("unknown command %q", c.Cmd)
	}
	return c, err
}

// encode is one wire line.
func encode(v any) []byte {
	b, _ := json.Marshal(v)
	return append(b, '\n')
}

// unmarshalStrict decodes one JSON value and nothing after it.
func unmarshalStrict(b []byte, v any) error {
	dec := json.NewDecoder(bytes.NewReader(b))
	if err := dec.Decode(v); err != nil {
		return err
	}
	if dec.More() {
		return fmt.Errorf("trailing data")
	}
	return nil
}
