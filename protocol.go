package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
)

// The wire between a picker and the daemon: newline-delimited JSON over
// the Unix socket, a Command per line in, a State per line out. The daemon
// sends the state when a picker connects and whenever it changes, and to
// the picker that sent a command with an id, a state carrying that id as
// reply once the command has been applied, so the picker can tell the
// answer from a state that was already on its way.

// Command is one line from a picker. Fields other than Cmd are read only
// by the commands that take them.
type Command struct {
	Cmd        string  `json:"cmd"`
	ID         int     `json:"id,omitempty"`         // echoed as reply on the state that answers this command
	H          float64 `json:"h,omitempty"`          // hsl
	S          float64 `json:"s,omitempty"`          // hsl
	L          float64 `json:"l,omitempty"`          // hsl
	Brightness int     `json:"brightness,omitempty"` // brightness: the level, 1-100
	On         bool    `json:"on,omitempty"`         // power
	Toggle     bool    `json:"toggle,omitempty"`     // power: the other way from what is shown, whatever On says
	Slot       int     `json:"slot,omitempty"`       // preset, store, clear, move, key
	To         int     `json:"to,omitempty"`         // move
	Key        string  `json:"key,omitempty"`        // key; "" clears
	Room       string  `json:"room,omitempty"`       // room
	Bridge     string  `json:"bridge,omitempty"`     // pair: the bridge's address; empty looks for one on the network
	Cancel     bool    `json:"cancel,omitempty"`     // pair: stop pairing
}

// The commands. hsl and brightness set values; how a key press or a wheel
// click maps to a value is the picker's business. begin and end bracket a
// drag, so its edits are one undo step however long it pauses; edits
// outside a bracket close their step once they stop for a moment. pair
// finds a bridge (or takes its address), waits for the link button and
// writes the key the bridge is then opened with; the state reports how
// it is going. reconnect reopens the bridge after pairing done elsewhere.
const (
	cmdHsl        = "hsl"
	cmdBrightness = "brightness"
	cmdPower      = "power"
	cmdPreset     = "preset"
	cmdStore      = "store"
	cmdClear      = "clear"
	cmdMove       = "move"
	cmdKey        = "key"
	cmdPress      = "press" // Key: apply the preset that has it
	cmdUndo       = "undo"
	cmdRedo       = "redo"
	cmdRoom       = "room"
	cmdBegin      = "begin"
	cmdEnd        = "end"
	cmdReconnect  = "reconnect"
	cmdPair       = "pair" // Bridge, Cancel: pair with a bridge; see pairing in statemachine.go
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
	Read        bool      `json:"read"`        // the room shown has answered a read since the visit began or the room changed
	Unreachable bool      `json:"unreachable"` // the bridge did not answer the last read or send
	Status      string    `json:"status"`      // the last error, "" when all is well
	Bridge      string    `json:"bridge"`      // "ok", "unpaired", or why the bridge could not be opened
	Pending     bool      `json:"pending"`     // sends handed to the bridge and not yet answered
	// Pairing, started by the pair command.
	Pairing    string `json:"pairing"`         // "", discovering, button (press the link button) or failed
	PairBridge string `json:"pairBridge"`      // the bridge being paired, or found
	PairNote   string `json:"pairNote"`        // why pairing failed, or where the key went when it succeeded
	PairWait   int    `json:"pairWait"`        // seconds left for the link button
	Reply      int    `json:"reply,omitempty"` // the id of the command this state answers; 0 otherwise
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
		Reading: e.reading, Read: e.read, Unreachable: e.unreachable, Status: e.status,
		Bridge: bridgeOK, Pending: e.pending > 0,
		Pairing: e.pairing.phase, PairBridge: e.pairing.ip, PairNote: e.pairing.note,
	}
	if e.pairing.phase == pairButton {
		st.PairWait = pairAttempts - e.pairing.attempts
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
		on := c.On
		if c.Toggle {
			on = !e.on // a client's toggle is against the machine's state, not its own copy of it
		}
		e.edit(func() { e.setPower(on) })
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
	case cmdPress:
		e.pressKey(c.Key)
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
	case cmdPair:
		e.pair(c.Bridge, c.Cancel)
	case cmdReconnect:
		e.connect() // after pairing, with a picker open: read the room now
		e.refresh()
	default:
		return fmt.Errorf("unknown command %q", c.Cmd)
	}
	return nil
}

// ---- The wire ----

// socketPath is where the daemon listens: in the login's runtime
// directory, which systemd's %t names too.
func socketPath() string {
	if dir := os.Getenv("XDG_RUNTIME_DIR"); dir != "" {
		return filepath.Join(dir, "huelight.sock")
	}
	return filepath.Join(os.TempDir(), fmt.Sprintf("huelight-%d.sock", os.Getuid()))
}

// encode is one wire line.
func encode(v any) []byte {
	b, _ := json.Marshal(v)
	return append(b, '\n')
}

// decodeCommand parses one line, refusing anything but an object with cmd.
func decodeCommand(line []byte, c *Command) error {
	*c = Command{}
	dec := json.NewDecoder(bytes.NewReader(line))
	if err := dec.Decode(c); err != nil {
		return fmt.Errorf("bad command: %v", err)
	}
	if dec.More() {
		return fmt.Errorf("bad command: trailing data")
	}
	if c.Cmd == "" {
		return fmt.Errorf("bad command: no cmd")
	}
	return nil
}
