package main

import (
	"fmt"
	"strings"

	tea "github.com/charmbracelet/bubbletea"
)

// The terminal picker: a view of the state machine running in the daemon.
// It keeps only what is its own (the cursor, a drag, the room list, the
// key prompt) and draws the state the daemon publishes; every input
// becomes a command to it over the socket.

type section int

const (
	secRoom section = iota
	secSlider
	secPower
	secPreset
)

type dragKind int

const (
	dragNone dragKind = iota
	dragSwatch
	dragPreset
)

type Model struct {
	link    link
	connect func() link // opens the link; after pairing when started with -setup
	st      State
	linked  bool   // a state has arrived
	linkErr string // why the daemon cannot be reached, "" when it can

	setup    *setupState // non-nil while pairing with a bridge
	paired   bool        // reconnect sent; states still saying unpaired are old
	wantRoom string      // -room: asked for once the daemon answers
	// After pairing, where the configuration went is shown until the
	// reading the daemon started on reconnecting has landed.
	note      string
	noteShown bool

	roomOpen  bool
	roomIndex int

	awaitingKey  bool
	awaitingSlot int

	cursorActive  bool
	cursorSection section
	cursorIndex   int

	// A preset just moved: when the state answering the move arrives the
	// cursor goes to where it landed, which a collapsed row may have
	// shifted. Until then another move would be computed from the old
	// grid, so it waits.
	follow   *Preset
	followAt int
	followID int // the move's command id, echoed as the answer's reply
	nextID   int

	drag          dragKind
	dragIndex     int
	dragFromX     int
	dragFromY     int
	dragMoved     bool
	hoverSlot     int
	fieldDrag     bool
	hueDrag       bool
	sliderDrag    int
	mouseX        int
	mouseY        int
	pointer       string
	width, height int
	bg            RGB
}

type startMsg struct{} // Init cannot change the model; the link opens here

// newModel makes a picker that connects when it starts; with setup it
// opens the setup screen and has the daemon pair a bridge.
func newModel(connect func() link, room string, bg RGB, setup bool) Model {
	m := Model{
		connect:    connect,
		wantRoom:   room,
		sliderDrag: -1,
		hoverSlot:  -1,
		bg:         bg,
		st:         State{Presets: normalizePresets(nil), Selected: -1},
	}
	m.st.Presets[0] = defaultPreset.clone()
	if setup {
		m.setup = newSetup()
	}
	return m
}

func (m Model) Init() tea.Cmd {
	return func() tea.Msg { return startMsg{} }
}

// send hands a command to the daemon.
func (m *Model) send(c Command) {
	if m.link != nil {
		m.link.send(c)
	}
}

// ---- Presets ----

func (m *Model) presetAt(i int) *Preset { return m.st.presetAt(i) }

func (m *Model) keyFor(i int) string {
	if p := m.presetAt(i); p != nil {
		return p.Key
	}
	return ""
}

// ---- Colour, brightness and power ----

func (m *Model) setHsl(h, s, l float64) {
	m.send(Command{Cmd: cmdHsl, H: wrapHue(h), S: clamp(s, 0, 1), L: clamp(l, 0, 1)})
}

func (m *Model) setBrightness(v int) {
	m.send(Command{Cmd: cmdBrightness, Brightness: int(clamp(float64(v), 1, 100))})
}

func (m *Model) setPower(on bool) { m.send(Command{Cmd: cmdPower, On: on}) }

// nudge moves the slider under the cursor by one step, ten with big, from
// the value it shows: the mapping from a key to a value is the picker's.
func (m *Model) nudge(dx int, big bool) {
	step := float64(dx)
	if big {
		step *= 10
	}
	switch m.cursorIndex {
	case 0:
		m.setHsl(m.st.Hue+step, m.st.Sat, m.st.Light)
	case 1:
		m.setHsl(m.st.Hue, m.st.Sat+step/100, m.st.Light)
	case 2:
		m.setHsl(m.st.Hue, m.st.Sat, m.st.Light+step/100)
	default:
		m.setBrightness(m.st.Brightness + int(step))
	}
}

func (m *Model) applyPreset(i int) { m.send(Command{Cmd: cmdPreset, Slot: i}) }
func (m *Model) storePreset(i int) { m.send(Command{Cmd: cmdStore, Slot: i}) }
func (m *Model) clearPreset(i int) { m.send(Command{Cmd: cmdClear, Slot: i}) }

// movePreset asks for the move. With follow, the cursor goes to the
// preset once the machine says where it landed (the keyboard move).
func (m *Model) movePreset(from, to int, follow bool) {
	c := Command{Cmd: cmdMove, Slot: from, To: to}
	// The daemon checks the move; the cursor follows only one this picker
	// expects to happen, by its copy of the presets.
	if p := m.presetAt(from); follow && p != nil && to > 0 && to < len(m.st.Presets) && from != to {
		if from == 0 {
			p = &Preset{H: defaultPreset.H, S: defaultPreset.S, L: defaultPreset.L, B: intp(*defaultPreset.B)}
		}
		m.nextID++
		c.ID = m.nextID
		m.follow, m.followAt, m.followID = p.clone(), to, c.ID
	}
	m.send(c)
}

// ---- Preset keys ----

func (m *Model) keyTarget() int {
	if m.cursorActive && m.cursorSection == secPreset && m.presetAt(m.cursorIndex) != nil {
		return m.cursorIndex
	}
	if m.st.Selected >= 0 && m.presetAt(m.st.Selected) != nil {
		return m.st.Selected
	}
	return -1
}

func (m *Model) beginKeyAssign() {
	t := m.keyTarget()
	if t < 0 {
		return
	}
	m.awaitingSlot, m.awaitingKey = t, true
}

func (m *Model) finishKeyAssign(t string) {
	m.awaitingKey = false
	target := m.awaitingSlot
	m.awaitingSlot = -1
	if t == "." {
		m.send(Command{Cmd: cmdKey, Slot: target})
	} else if allowedKey(t) {
		m.send(Command{Cmd: cmdKey, Slot: target, Key: t})
	}
}

func (m *Model) cancelKeyAssign() bool {
	if !m.awaitingKey {
		return false
	}
	m.awaitingKey, m.awaitingSlot = false, -1
	return true
}

// pressKey applies the preset with that key, if any has it: the daemon
// looks the key up. The cursor points at the slot this picker knows for it.
func (m *Model) pressKey(key string) {
	for i := range m.st.Presets {
		if m.keyFor(i) == key && m.presetAt(i) != nil {
			m.pointAt(secPreset, i)
			break
		}
	}
	m.send(Command{Cmd: cmdPress, Key: key})
}

// ---- Cursor ----

func (m *Model) pointAt(sec section, index int) {
	m.cursorSection, m.cursorIndex, m.cursorActive = sec, index, true
}

func (m *Model) moveCursor(dx, dy int, big bool) {
	if !m.cursorActive {
		m.cursorActive = true
		return
	}
	cols := presetColumns
	switch m.cursorSection {
	case secRoom:
		if dy > 0 {
			m.pointAt(secSlider, 0)
		}
	case secSlider:
		if dx != 0 {
			m.nudge(dx, big)
			return
		}
		if dy < 0 {
			if m.cursorIndex > 0 {
				m.cursorIndex--
			} else {
				m.pointAt(secRoom, 0)
			}
		} else if m.cursorIndex < 3 {
			m.cursorIndex++
		} else {
			m.pointAt(secPower, m.powerIndex())
		}
	case secPower:
		if dx != 0 {
			if dx > 0 {
				m.cursorIndex = 1
			} else {
				m.cursorIndex = 0
			}
		} else if dy < 0 {
			m.pointAt(secSlider, 3)
		} else {
			m.pointAt(secPreset, 0)
		}
	default:
		if dx != 0 {
			m.cursorIndex = int(clamp(float64(m.cursorIndex+dx), 0, float64(len(m.st.Presets)-1)))
		} else if dy < 0 {
			if m.cursorIndex < cols {
				m.pointAt(secPower, m.powerIndex())
			} else {
				m.cursorIndex -= cols
			}
		} else if m.cursorIndex+cols < len(m.st.Presets) {
			m.cursorIndex += cols
		}
	}
}

func (m *Model) powerIndex() int {
	if m.st.On {
		return 0
	}
	return 1
}

func (m *Model) shiftPreset(dx, dy int) {
	if !m.cursorActive || m.cursorSection != secPreset || m.follow != nil {
		return
	}
	from := m.cursorIndex
	if from <= 0 || m.presetAt(from) == nil {
		return
	}
	to := from + dx
	if dx == 0 {
		to = from + dy*presetColumns
	}
	if to <= 0 || to >= len(m.st.Presets) {
		return
	}
	m.movePreset(from, to, true)
}

func (m *Model) activateCursor() {
	if !m.cursorActive {
		return
	}
	switch m.cursorSection {
	case secRoom:
		m.toggleRoomList()
	case secPower:
		m.setPower(m.cursorIndex == 0)
	case secPreset:
		if m.presetAt(m.cursorIndex) != nil {
			m.applyPreset(m.cursorIndex)
		} else {
			m.storePreset(m.cursorIndex)
		}
	}
}

func (m *Model) deleteAtCursor() {
	if m.cursorActive && m.cursorSection == secPreset {
		m.clearPreset(m.cursorIndex)
	}
}

// clampCursor keeps the cursor inside the grid the state has now.
func (m *Model) clampCursor() {
	if m.cursorSection == secPreset && m.cursorIndex >= len(m.st.Presets) {
		m.cursorIndex = len(m.st.Presets) - 1
	}
}

// ---- Rooms ----

func (m *Model) toggleRoomList() {
	m.roomOpen = !m.roomOpen
	if m.roomOpen {
		m.roomIndex = 0
		for i, r := range m.st.Rooms {
			if r == m.st.Room {
				m.roomIndex = i
			}
		}
	}
}

// setRoom asks for a room; the daemon drops a choice of the one shown.
func (m *Model) setRoom(name string) {
	if name != "" {
		m.send(Command{Cmd: cmdRoom, Room: name})
	}
}

// ---- Update ----

func (m Model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.width, m.height = msg.Width, msg.Height
		return m, nil
	case startMsg:
		if m.link == nil {
			m.link = m.connect()
		}
		return m, nil
	case linkMsg:
		// A connection came up or went down: either way the answer to a
		// move sent on the old one will not come.
		m.follow = nil
		if msg.err != nil {
			m.linkErr = msg.err.Error()
		} else {
			m.linkErr = ""
		}
		return m, nil
	case stateMsg:
		return m.onState(msg.st)
	case tea.KeyMsg:
		if m.setup != nil {
			return m.onSetupKey(msg)
		}
		return m.onKey(msg)
	case tea.MouseMsg:
		if m.setup != nil {
			return m, nil
		}
		return m.onMouse(msg)
	}
	return m, nil
}

// onState takes what the daemon published and fits the cursor to it.
func (m Model) onState(st State) (tea.Model, tea.Cmd) {
	first := !m.linked
	m.st, m.linked = st, true
	if first && m.wantRoom != "" && st.Room != m.wantRoom {
		m.send(Command{Cmd: cmdRoom, Room: m.wantRoom})
	}
	if st.Bridge != bridgeUnpaired {
		m.paired = false
	}
	if m.setup == nil && st.Bridge == bridgeUnpaired && !m.paired {
		m.setup = newSetup() // the daemon has no bridge yet: pair one
	}
	if m.setup != nil {
		if !m.setup.started {
			if st.Pairing == "" {
				m.beginPairing()
			} else {
				m.setup.started = true // another picker is pairing already: follow that run
			}
		}
		m.onSetupState(st)
		if m.setup != nil {
			return m, nil
		}
	}
	if m.note != "" {
		if st.Reading {
			m.noteShown = true
		} else if m.noteShown {
			m.note, m.noteShown = "", false
		}
	}
	if m.follow != nil && st.Reply == m.followID {
		if i := indexOf(st.Presets, m.follow, m.followAt); i >= 0 {
			m.cursorIndex = i
		}
		m.follow = nil
	}
	m.clampCursor()
	return m, nil
}

func (m Model) onKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	k := msg.String()
	if m.roomOpen {
		switch k {
		case "esc", "q":
			m.roomOpen = false
		case "up":
			if m.roomIndex > 0 {
				m.roomIndex--
			}
		case "down":
			if m.roomIndex < len(m.st.Rooms)-1 {
				m.roomIndex++
			}
		case "enter", " ":
			m.roomOpen = false
			if m.roomIndex >= 0 && m.roomIndex < len(m.st.Rooms) {
				m.setRoom(m.st.Rooms[m.roomIndex])
			}
		case "ctrl+c":
			return m, tea.Quit
		}
		return m, nil
	}
	switch k {
	case "ctrl+c":
		return m, tea.Quit
	case "esc":
		if m.cancelKeyAssign() {
			return m, nil
		}
		return m, tea.Quit
	case "ctrl+z":
		m.cancelKeyAssign()
		m.send(Command{Cmd: cmdUndo})
		return m, nil
	case "ctrl+y":
		m.cancelKeyAssign()
		m.send(Command{Cmd: cmdRedo})
		return m, nil
	}
	if m.awaitingKey {
		// Whatever follows the dot ends the wait; only a plain printable
		// character becomes the key, anything else is a no-op.
		t := ""
		if msg.Type == tea.KeyRunes && len(msg.Runes) == 1 && !msg.Alt {
			t = string(msg.Runes)
		}
		m.finishKeyAssign(t)
		return m, nil
	}
	switch k {
	case ".":
		m.beginKeyAssign()
		return m, nil
	case "up", "down", "left", "right", "shift+up", "shift+down", "shift+left", "shift+right":
		dx, dy := 0, 0
		switch strings.TrimPrefix(k, "shift+") {
		case "up":
			dy = -1
		case "down":
			dy = 1
		case "left":
			dx = -1
		case "right":
			dx = 1
		}
		shift := strings.HasPrefix(k, "shift+")
		if shift && m.cursorActive && m.cursorSection == secPreset {
			m.shiftPreset(dx, dy)
			return m, nil
		}
		m.moveCursor(dx, dy, shift)
		return m, nil
	case "enter", " ":
		m.activateCursor()
		return m, nil
	case "delete", "backspace":
		m.deleteAtCursor()
		return m, nil
	case "tab", "shift+tab":
		return m, nil
	}
	if msg.Type == tea.KeyRunes && len(msg.Runes) == 1 && !msg.Alt {
		t := string(msg.Runes)
		if allowedKey(t) {
			m.pressKey(t)
		}
	}
	return m, nil
}

func (m Model) statusLine() string {
	switch {
	case m.linkErr != "":
		return "Cannot reach the huelight daemon: " + m.linkErr
	case !m.linked:
		return "Connecting to the huelight daemon…"
	case m.note != "":
		return m.note
	case m.st.Bridge != bridgeOK && m.st.Bridge != bridgeUnpaired:
		return m.st.Bridge
	case m.awaitingKey:
		return "Press a key for the preset (. clears)"
	case m.st.Status != "":
		return m.st.Status
	case m.st.Unreachable:
		return "Hue bridge unreachable"
	case m.st.Reading:
		return "Reading the room…"
	}
	return fmt.Sprintf("%s · %d%%", strings.ToUpper(hexOf(hslToRGB(m.st.Hue, m.st.Sat, m.st.Light))), m.st.Brightness)
}
