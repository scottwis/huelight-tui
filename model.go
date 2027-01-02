package main

import (
	"fmt"
	"strings"
	"time"

	tea "github.com/charmbracelet/bubbletea"
)

// The terminal picker: a view of the state machine. It keeps only what is
// its own (the cursor, a drag, the room list, the key prompt) and draws
// the state the machine reports; every input becomes a command to it.
// The machine runs in this process for now; its I/O and timers come back
// through the program as messages (teaHost, main.go).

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
	sm       *machine
	st       State
	quitting bool // quit once the bridge has every send

	setup *setupState // non-nil while pairing with a bridge
	note  string      // shown in place of the status until the next reading lands

	roomOpen  bool
	roomIndex int

	awaitingKey  bool
	awaitingSlot int

	cursorActive  bool
	cursorSection section
	cursorIndex   int

	// A preset just moved: when the next state arrives the cursor goes to
	// where it landed, which a collapsed row may have shifted. Until then
	// another move would be computed from the old grid, so it waits.
	follow   *Preset
	followAt int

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
	tick          int
	width, height int
	bg            RGB
}

type (
	startMsg struct{} // Init cannot change the model, so the first read starts here
	tickMsg  time.Time
)

func newModel(sm *machine, bg RGB) Model {
	m := Model{
		sm:         sm,
		sliderDrag: -1,
		hoverSlot:  -1,
		bg:         bg,
	}
	m.st = sm.state()
	if m.st.Bridge == bridgeUnpaired {
		m.setup = newSetup()
	}
	return m
}

func (m Model) Init() tea.Cmd {
	if m.setup != nil {
		return tea.Batch(discoverCmd(), tickCmd())
	}
	// Init has a value receiver, so a read started here would not be
	// recorded as in flight; Update starts it on the live machine instead.
	return tea.Batch(func() tea.Msg { return startMsg{} }, tickCmd())
}

func tickCmd() tea.Cmd {
	return tea.Tick(time.Second, func(t time.Time) tea.Msg { return tickMsg(t) })
}

// send hands a command to the state machine.
func (m *Model) send(c Command) { m.sm.apply(c) }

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
	p := m.presetAt(from)
	if p == nil || to <= 0 || to >= len(m.st.Presets) || from == to {
		return
	}
	if follow {
		if from == 0 {
			p = &Preset{H: defaultPreset.H, S: defaultPreset.S, L: defaultPreset.L, B: intp(*defaultPreset.B)}
		}
		m.follow, m.followAt = p.clone(), to
	}
	m.send(Command{Cmd: cmdMove, Slot: from, To: to})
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

// pressKey applies the preset with that key, if any has it.
func (m *Model) pressKey(key string) bool {
	for i := range m.st.Presets {
		if m.keyFor(i) == key && m.presetAt(i) != nil {
			m.pointAt(secPreset, i)
			m.applyPreset(i)
			return true
		}
	}
	return false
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

func (m *Model) setRoom(name string) {
	if name != "" && name != m.st.Room {
		m.send(Command{Cmd: cmdRoom, Room: name})
	}
}

// quit records an open edit step and sends what the debounce still holds
// before the program ends, so the lights match what the screen showed.
func (m *Model) quit() tea.Cmd {
	m.sm.quit()
	if m.sm.pending > 0 {
		// Update quits once the bridge has everything.
		m.quitting = true
		return nil
	}
	return tea.Quit
}

// ---- Update ----

// Update handles the input, then takes the machine's state as it now is.
func (m Model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	mm, cmd := m.update(msg)
	nm, ok := mm.(Model)
	if !ok {
		return mm, cmd
	}
	nm.refresh()
	if nm.quitting && !nm.st.Pending {
		return nm, tea.Quit
	}
	return nm, cmd
}

func (m Model) update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.width, m.height = msg.Width, msg.Height
		return m, nil
	case startMsg:
		m.sm.start()
		return m, nil
	case tickMsg:
		m.tick++
		m.sm.checkFile() // the panel may have written the shared file
		if m.tick%5 == 0 {
			// Colour too every half minute, so changes made elsewhere show.
			m.sm.poll(m.tick%30 == 0)
		}
		return m, tickCmd()
	case sentMsg, readMsg, roomsMsg, debounceMsg, settleMsg, rereadMsg:
		m.sm.handle(msg)
		return m, nil
	case discoverMsg, pairMsg:
		if m.setup != nil {
			return m.onSetupMsg(msg)
		}
		return m, nil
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

// refresh takes the machine's state and fits the cursor to it.
func (m *Model) refresh() {
	m.st = m.sm.state()
	if !m.st.Reading {
		m.note = ""
	}
	if m.follow != nil {
		if i := indexOf(m.st.Presets, m.follow, m.followAt); i >= 0 {
			m.cursorIndex = i
		}
		m.follow = nil
	}
	m.clampCursor()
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
			return m, m.quit()
		}
		return m, nil
	}
	switch k {
	case "ctrl+c":
		return m, m.quit()
	case "esc":
		if m.cancelKeyAssign() {
			return m, nil
		}
		return m, m.quit()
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
		if allowedKey(t) && m.pressKey(t) {
			return m, nil
		}
	}
	return m, nil
}

func (m Model) statusLine() string {
	switch {
	case m.quitting:
		return "sending…"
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
