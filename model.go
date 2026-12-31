package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"
	"time"

	tea "github.com/charmbracelet/bubbletea"
)

// The terminal twin of the shell panel: the same colour field, sliders,
// power buttons, preset grid with keys, undo and redo, and the same state
// file, so what one picker saves the other shows.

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
	bridge    *Bridge
	bridgeErr string
	setup     *setupState // non-nil while pairing with a bridge
	statePath string
	byRoom    map[string]RoomPresets // presets of the rooms not shown

	room      string
	rooms     []string
	roomOpen  bool
	roomIndex int

	// What the picker shows: observed, with want laid over it. Edits write
	// want and reads write observed; nothing writes these directly except
	// show(), so a read can never take an edit away and an edit never has
	// to guard against a read.
	hue, sat, light float64
	white           bool // the shown colour is the default preset's temperature
	brightness      int
	on              bool

	observed lights  // the room as the bridge last reported it
	want     partial // edits the bridge has not confirmed yet

	reading     bool
	unreachable bool

	presets    []*Preset
	defaultKey string
	undoStack  []Snapshot
	redoStack  []Snapshot
	selected   int

	editBase *Snapshot
	nudgeSeq int

	awaitingKey  bool
	awaitingSlot int

	cursorActive  bool
	cursorSection section
	cursorIndex   int

	editGen      int     // bumped by every edit; a send that completes with it unchanged has confirmed all of want
	sent         partial // what the in-flight send carries
	sentGen      int     // editGen when it was sent
	sentRoom     string
	inFlight     bool
	sendQueued   bool
	sendSeq      int
	writeGen     int       // bumped when a send completes; a read begun before that is stale
	confirmedAt  time.Time // when the bridge last confirmed a send
	wantFull     bool      // the next read fetches the colour too
	readInFlight bool
	readRetry    int
	scheduledGen int        // editGen the debounce was last started for
	sendRetries  int        // failed attempts at the current want
	flush        tea.Cmd    // a send started by a room switch, picked up by Update
	parting      []roomEdit // edits of rooms left while a send was in flight; sent in order when it ends
	sentOpts     SetOpts    // what the in-flight send asks the bridge for
	quitting     bool       // waiting for sends to finish before quitting
	stateBad     bool       // the state file did not parse; back it up before the first save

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
	lastSavedAt   time.Time
	fileMod       time.Time
	tick          int
	width, height int
	bg            RGB
	status        string
}

type (
	startMsg    struct{} // Init cannot change the model, so the first read starts here
	tickMsg     time.Time
	debounceMsg int
	settleMsg   int
	sentMsg     struct{ err error }
	rereadMsg   int // a dropped full read is tried again once sends settle
	readMsg     struct {
		room    string
		gen     int       // writeGen when the read began
		started time.Time // when it began
		st      RoomState
		err     error
		full    bool
	}
	roomsMsg struct {
		names []string
		err   error
	}
)

// lights is a room's colour, brightness and power.
type lights struct {
	hue, sat, light float64
	white           bool // the colour is the default preset's temperature, not an xy colour
	brightness      int
	on              bool
}

// partial is some of a room's lights fields: the edits waiting for the
// bridge, or the ones a send carried.
type partial struct {
	colour, bright, power bool // which fields are set
	lights                     // white travels with colour
}

func (p partial) empty() bool { return !p.colour && !p.bright && !p.power }

// without clears the fields q has set.
func (p partial) without(q partial) partial {
	p.colour = p.colour && !q.colour
	p.white = p.white && p.colour
	p.bright = p.bright && !q.bright
	p.power = p.power && !q.power
	return p
}

// unsent reports whether an edit has not been carried by a send yet. want
// stays until the bridge confirms, so it alone does not say.
func (m *Model) unsent() bool { return !m.want.empty() && m.editGen != m.sentGen }

// pendingSend starts the debounce for an edit, once per edit: mouse motion
// after it must not keep pushing the send back.
func (m *Model) pendingSend() tea.Cmd {
	if m.unsent() && m.scheduledGen != m.editGen {
		m.scheduledGen = m.editGen
		return m.scheduleSend()
	}
	return nil
}

// over lays the set fields of p over l.
func (p partial) over(l lights) lights {
	if p.colour {
		l.hue, l.sat, l.light, l.white = p.hue, p.sat, p.light, p.white
	}
	if p.bright {
		l.brightness = p.brightness
	}
	if p.power {
		l.on = p.on
	}
	return l
}

// settleAfterSend is how long after a confirmed send a read may still
// report the state from before it; such reads are discarded.
const settleAfterSend = 1500 * time.Millisecond

func newModel(room string, bg RGB, forceSetup bool) Model {
	m := Model{
		statePath:  statePath(),
		observed:   lights{hue: 30, sat: 0.2, light: 0.9, brightness: 100, on: true},
		selected:   -1,
		sliderDrag: -1,
		hoverSlot:  -1,
		wantFull:   true,
		bg:         bg,
	}
	m.show()
	st, err := loadStateFile(m.statePath)
	if err != nil {
		if _, statErr := os.Stat(m.statePath); statErr == nil {
			m.stateBad = true
		}
	}
	m.applyFile(st)
	if m.room == "" {
		// No room named: take Basement, or the first room the file has.
		pick := "Basement"
		if _, ok := m.byRoom[pick]; !ok && len(m.byRoom) > 0 {
			keys := make([]string, 0, len(m.byRoom))
			for k := range m.byRoom {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			pick = keys[0]
		}
		m.room = pick
		if next, ok := m.byRoom[pick]; ok {
			delete(m.byRoom, pick)
			m.presets, m.defaultKey = normalizePresets(next.Presets), next.DefaultKey
		}
	}
	if room != "" && room != m.room {
		m.switchRoom(room)
	}
	m.rooms = []string{m.room}
	if fi, err := os.Stat(m.statePath); err == nil {
		m.fileMod = fi.ModTime()
	}
	b, err := newBridge()
	switch {
	case forceSetup || errors.Is(err, errNoConfig):
		m.setup = newSetup()
	case err != nil:
		m.bridgeErr = err.Error()
		m.unreachable = true
	default:
		m.bridge = b
	}
	m.selected = m.findPreset(m.hue, m.sat, m.light)
	return m
}

func (m *Model) applyFile(st StateFile) {
	room := st.Room
	if room == "" {
		room = m.room
	}
	m.byRoom = map[string]RoomPresets{}
	for k, v := range st.Rooms {
		if k != room {
			m.byRoom[k] = v
		}
	}
	st.Room = room
	cur := st.current()
	m.presets = cur.Presets
	m.defaultKey = cur.DefaultKey
	m.undoStack = st.Undo
	m.redoStack = st.Redo
	if room != m.room {
		m.enterRoom(room)
	}
	if m.cursorSection == secPreset && m.cursorIndex >= len(m.presets) {
		m.cursorIndex = len(m.presets) - 1
	}
}

func (m Model) Init() tea.Cmd {
	if m.setup != nil {
		return tea.Batch(discoverCmd(), tickCmd())
	}
	// Init has a value receiver, so a read started here would not be
	// recorded as in flight; Update starts it on the live model instead.
	return tea.Batch(func() tea.Msg { return startMsg{} }, tickCmd())
}

func tickCmd() tea.Cmd {
	return tea.Tick(time.Second, func(t time.Time) tea.Msg { return tickMsg(t) })
}

// ---- Presets ----

func (m *Model) presetAt(i int) *Preset {
	if i == 0 {
		return &defaultPreset
	}
	if i < 0 || i >= len(m.presets) {
		return nil
	}
	return m.presets[i]
}

func (m *Model) samePreset(p *Preset, h, s, l float64) bool {
	if p == nil {
		return false
	}
	if p.B != nil && abs(float64(*p.B-m.brightness)) > 1 {
		return false
	}
	dh := abs(p.H - h)
	if 360-dh < dh {
		dh = 360 - dh
	}
	return (dh <= 1.5 || p.S < 0.02) && abs(p.S-s) <= 0.015 && abs(p.L-l) <= 0.015
}

func abs(v float64) float64 {
	if v < 0 {
		return -v
	}
	return v
}

func (m *Model) findPreset(h, s, l float64) int {
	for i := range m.presets {
		if m.samePreset(m.presetAt(i), h, s, l) {
			return i
		}
	}
	return -1
}

func (m *Model) keyFor(i int) string {
	if i == 0 {
		return m.defaultKey
	}
	if p := m.presetAt(i); p != nil {
		return p.Key
	}
	return ""
}

func (m *Model) slotForKey(key string) int {
	if key == "" {
		return -1
	}
	for i := range m.presets {
		if m.keyFor(i) == key {
			return i
		}
	}
	return -1
}

// ---- Colour, brightness and power ----

// show derives what the picker displays: the bridge's state with the
// unconfirmed edits over it. It is the only writer of those fields.
func (m *Model) show() {
	// Colour and brightness waiting for the next On are moot once the
	// lights are on without them: an Off that failed, or something else
	// turning them on.
	if m.observed.on && !m.want.power {
		m.want.colour, m.want.white, m.want.bright = false, false, false
	}
	l := m.want.over(m.observed)
	m.hue, m.sat, m.light, m.white, m.brightness, m.on = l.hue, l.sat, l.light, l.white, l.brightness, l.on
}

// edited records that want changed and shows it.
func (m *Model) edited() {
	m.editGen++
	m.show()
}

func (m *Model) setHsl(h, s, l float64, fromPreset bool) {
	m.want.colour, m.want.white = true, false
	m.want.hue, m.want.sat, m.want.light = wrapHue(h), clamp(s, 0, 1), clamp(l, 0, 1)
	m.want.power, m.want.on = true, true // an edit turns the lights on, and supersedes a queued Off
	m.edited()
	if !fromPreset {
		m.selected = m.findPreset(m.hue, m.sat, m.light)
	}
}

func (m *Model) setBrightness(v int, fromPreset bool) {
	m.want.bright = true
	m.want.brightness = int(clamp(float64(v), 1, 100))
	m.want.power, m.want.on = true, true
	m.edited()
	if !fromPreset {
		m.selected = m.findPreset(m.hue, m.sat, m.light)
	}
}

// setPower turns the lights on or off. Colour and brightness edits stay
// in want while off: they are shown, and sent with the next On.
func (m *Model) setPower(on bool) {
	m.want.power, m.want.on = true, on
	m.edited()
}

func (m *Model) nudge(dx int, big bool) {
	step := 1.0
	if big {
		step = 10
	}
	switch m.cursorIndex {
	case 0:
		m.setHsl(m.hue+float64(dx)*step, m.sat, m.light, false)
	case 1:
		m.setHsl(m.hue, m.sat+float64(dx)*step/100, m.light, false)
	case 2:
		m.setHsl(m.hue, m.sat, m.light+float64(dx)*step/100, false)
	default:
		m.setBrightness(m.brightness+dx*int(step), false)
	}
}

// ---- History ----

func (m *Model) snapshot() Snapshot {
	ps := make([]*Preset, len(m.presets))
	for i, p := range m.presets {
		ps[i] = p.clone()
	}
	dk, h, s, l, b, on := m.defaultKey, m.hue, m.sat, m.light, m.brightness, m.on
	return Snapshot{Room: m.room, Presets: ps, DefaultKey: &dk, H: &h, S: &s, L: &l, White: m.white, Brightness: &b, On: &on}
}

func (m *Model) beginEdit() {
	if m.editBase == nil {
		snap := m.snapshot()
		m.editBase = &snap
	}
}

func (m *Model) endEdit() {
	if m.editBase == nil {
		return
	}
	before := *m.editBase
	m.editBase = nil
	if before.equal(m.snapshot()) {
		return
	}
	m.undoStack = append(m.undoStack, before)
	if len(m.undoStack) > historyLimit {
		m.undoStack = m.undoStack[len(m.undoStack)-historyLimit:]
	}
	m.redoStack = []Snapshot{}
	m.saveState()
}

func (m *Model) edit(change func()) {
	m.endEdit() // a slider nudge still settling is its own step, not part of this one
	m.beginEdit()
	change()
	m.endEdit()
}

// applySnapshot restores a step. One taken in another room switches back to
// that room and reports true: the caller reads that room's lights instead of
// sending the snapshot's colour to them.
func (m *Model) applySnapshot(snap Snapshot) bool {
	if snap.Room != "" && snap.Room != m.room {
		m.switchRoom(snap.Room)
		m.presets = normalizePresets(snap.Presets)
		if snap.DefaultKey != nil {
			m.defaultKey = *snap.DefaultKey
		}
		if m.cursorSection == secPreset && m.cursorIndex >= len(m.presets) {
			m.cursorIndex = len(m.presets) - 1
		}
		return true
	}
	m.presets = normalizePresets(snap.Presets)
	if snap.DefaultKey != nil {
		m.defaultKey = *snap.DefaultKey
	}
	on := m.on
	if snap.On != nil {
		on = *snap.On
	}
	// An off step keeps its colour and brightness too: shown now, and sent
	// when the lights next go on.
	m.want = partial{}
	m.want.power, m.want.on = true, on
	if snap.H != nil && snap.S != nil && snap.L != nil {
		m.want.colour = true
		m.want.hue, m.want.sat, m.want.light, m.want.white = *snap.H, *snap.S, *snap.L, snap.White
	}
	if snap.Brightness != nil {
		m.want.bright = true
		m.want.brightness = *snap.Brightness
	}
	m.edited()
	m.selected = m.findPreset(m.hue, m.sat, m.light)
	if m.cursorSection == secPreset && m.cursorIndex >= len(m.presets) {
		m.cursorIndex = len(m.presets) - 1
	}
	return false
}

// afterHistory is what follows an undo or redo: a read of the room it moved
// to, or the send of the colour it restored.
func (m *Model) afterHistory(roomChanged bool) tea.Cmd {
	if roomChanged {
		m.reading = true
		return m.readCmd(true)
	}
	return m.scheduleSend()
}

func (m *Model) undo() tea.Cmd {
	m.endEdit()
	if len(m.undoStack) == 0 {
		return nil
	}
	m.redoStack = append(m.redoStack, m.snapshot())
	if len(m.redoStack) > historyLimit {
		m.redoStack = m.redoStack[len(m.redoStack)-historyLimit:]
	}
	snap := m.undoStack[len(m.undoStack)-1]
	m.undoStack = m.undoStack[:len(m.undoStack)-1]
	moved := m.applySnapshot(snap)
	m.saveState()
	return m.afterHistory(moved)
}

func (m *Model) redo() tea.Cmd {
	m.endEdit()
	if len(m.redoStack) == 0 {
		return nil
	}
	m.undoStack = append(m.undoStack, m.snapshot())
	if len(m.undoStack) > historyLimit {
		m.undoStack = m.undoStack[len(m.undoStack)-historyLimit:]
	}
	snap := m.redoStack[len(m.redoStack)-1]
	m.redoStack = m.redoStack[:len(m.redoStack)-1]
	moved := m.applySnapshot(snap)
	m.saveState()
	return m.afterHistory(moved)
}

func (m *Model) saveState() {
	if m.stateBad {
		// Never write over a file that did not parse; keep it beside.
		_ = os.Rename(m.statePath, m.statePath+".bad-"+time.Now().Format("20060102-150405"))
		m.stateBad = false
	} else if fi, err := os.Stat(m.statePath); err == nil && !fi.ModTime().Equal(m.fileMod) {
		// The panel wrote since this process last read the file: take its
		// other rooms rather than writing stale ones over them.
		if st, err := loadStateFile(m.statePath); err == nil {
			if m.byRoom == nil {
				m.byRoom = map[string]RoomPresets{}
			}
			for k, v := range st.Rooms {
				if k != m.room {
					m.byRoom[k] = v
				}
			}
		}
	}
	rooms := map[string]RoomPresets{}
	for k, v := range m.byRoom {
		rooms[k] = v
	}
	rooms[m.room] = RoomPresets{Presets: m.presets, DefaultKey: m.defaultKey}
	st := StateFile{Room: m.room, Rooms: rooms, Undo: m.undoStack, Redo: m.redoStack}
	if err := saveStateFile(m.statePath, st); err != nil {
		m.status = "could not save presets: " + err.Error()
		return
	}
	m.lastSavedAt = time.Now()
	if fi, err := os.Stat(m.statePath); err == nil {
		m.fileMod = fi.ModTime()
	}
}

// ---- Slot edits ----

func (m *Model) commitPresets(next []*Preset, nextDefaultKey *string) {
	m.edit(func() {
		if nextDefaultKey != nil {
			m.defaultKey = *nextDefaultKey
		}
		m.presets = normalizePresets(next)
		m.selected = m.findPreset(m.hue, m.sat, m.light)
		if m.cursorSection == secPreset {
			m.cursorIndex = int(clamp(float64(m.cursorIndex), 0, float64(len(m.presets)-1)))
		}
	})
	m.saveState()
}

func (m *Model) copyPresets() []*Preset {
	next := make([]*Preset, len(m.presets))
	for i, p := range m.presets {
		next[i] = p.clone()
	}
	return next
}

func (m *Model) storePreset(i int) {
	if i <= 0 || i >= len(m.presets) {
		return
	}
	next := m.copyPresets()
	p := &Preset{H: round1(m.hue), S: round3(m.sat), L: round3(m.light), B: intp(m.brightness)}
	if next[i] != nil {
		p.Key = next[i].Key
	}
	next[i] = p
	m.commitPresets(next, nil)
	if j := m.indexOf(p, i); j >= 0 {
		m.selected = j // the slot just stored, not the first with this colour
	}
}

func round1(v float64) float64 { return float64(int(v*10+0.5)) / 10 }
func round3(v float64) float64 { return float64(int(v*1000+0.5)) / 1000 }

func (m *Model) clearPreset(i int) {
	if i <= 0 || i >= len(m.presets) || m.presets[i] == nil {
		return
	}
	next := m.copyPresets()
	next[i] = nil
	m.commitPresets(next, nil)
}

// movePreset moves (or, from the default slot, copies) a preset and
// returns it, so the caller can find where it landed.
func (m *Model) movePreset(from, to int) *Preset {
	if to <= 0 || to >= len(m.presets) || from == to || from < 0 || from >= len(m.presets) {
		return nil
	}
	next := m.copyPresets()
	if from == 0 {
		next[to] = &Preset{H: defaultPreset.H, S: defaultPreset.S, L: defaultPreset.L, B: intp(*defaultPreset.B)}
	} else {
		if next[from] == nil {
			return nil
		}
		next[from], next[to] = next[to], next[from]
	}
	moved := next[to]
	m.commitPresets(next, nil)
	return moved
}

func (m *Model) applyPreset(i int) {
	p := m.presetAt(i)
	if p == nil {
		return
	}
	m.setHsl(p.H, p.S, p.L, true)
	m.want.white = i == 0 // the default preset is a colour temperature, whatever is selected by send time
	if p.B != nil {
		m.setBrightness(*p.B, true)
	}
	m.selected = i
}

// ---- Preset keys ----

func (m *Model) keyTarget() int {
	if m.cursorActive && m.cursorSection == secPreset && m.presetAt(m.cursorIndex) != nil {
		return m.cursorIndex
	}
	if m.selected >= 0 && m.presetAt(m.selected) != nil {
		return m.selected
	}
	return -1
}

func (m *Model) assignKey(i int, key string) {
	if i < 0 || i >= len(m.presets) || m.presetAt(i) == nil {
		return
	}
	if key != "" && !allowedKey(key) {
		return
	}
	next := m.copyPresets()
	nextDefault := m.defaultKey
	for j := 1; j < len(next); j++ {
		if next[j] == nil {
			continue
		}
		k := next[j].Key
		if k == key {
			k = ""
		}
		if j == i {
			k = key
		}
		next[j].Key = k
	}
	if nextDefault == key {
		nextDefault = ""
	}
	if i == 0 {
		nextDefault = key
	}
	m.commitPresets(next, &nextDefault)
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
		m.assignKey(target, "")
	} else if allowedKey(t) {
		m.assignKey(target, t)
	}
}

func (m *Model) cancelKeyAssign() bool {
	if !m.awaitingKey {
		return false
	}
	m.awaitingKey, m.awaitingSlot = false, -1
	return true
}

// A preset key applies its preset; pressing it again changes nothing.
func (m *Model) pressKey(key string) bool {
	i := m.slotForKey(key)
	if i < 0 {
		return false
	}
	m.pointAt(secPreset, i)
	// The key of the preset already showing is a no-op, unless the lights
	// are off: then it turns them on with that preset, as a click would.
	if m.selected != i || !m.on {
		m.edit(func() { m.applyPreset(i) })
	}
	return true
}

// quit records an open edit step and sends what the debounce still holds
// before the program ends, so the lights match what the screen showed.
func (m *Model) quit() tea.Cmd {
	m.endEdit()
	if m.inFlight {
		// Let it finish; onSent then sends what is still unsent and quits.
		m.quitting = true
		m.status = "sending…"
		return nil
	}
	if cmd := m.send(); cmd != nil {
		return tea.Sequence(cmd, tea.Quit)
	}
	return tea.Quit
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
			m.beginEdit()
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
			m.cursorIndex = int(clamp(float64(m.cursorIndex+dx), 0, float64(len(m.presets)-1)))
		} else if dy < 0 {
			if m.cursorIndex < cols {
				m.pointAt(secPower, m.powerIndex())
			} else {
				m.cursorIndex -= cols
			}
		} else if m.cursorIndex+cols < len(m.presets) {
			m.cursorIndex += cols
		}
	}
}

func (m *Model) powerIndex() int {
	if m.on {
		return 0
	}
	return 1
}

func (m *Model) shiftPreset(dx, dy int) {
	if !m.cursorActive || m.cursorSection != secPreset {
		return
	}
	from := m.cursorIndex
	if from <= 0 || m.presets[from] == nil {
		return
	}
	to := from + dx
	if dx == 0 {
		to = from + dy*presetColumns
	}
	if to <= 0 || to >= len(m.presets) {
		return
	}
	if moved := m.movePreset(from, to); moved != nil {
		// Rows left empty are dropped, so the preset may not sit at `to`.
		if i := m.indexOf(moved, to); i >= 0 {
			m.cursorIndex = i
			return
		}
	}
	m.cursorIndex = int(clamp(float64(to), 0, float64(len(m.presets)-1)))
}

// indexOf finds where a preset put at slot `at` landed: commits copy the
// presets and drop empty rows, so it is at `at` or above it. -1 if gone.
func (m *Model) indexOf(p *Preset, at int) int {
	if at >= len(m.presets) {
		at = len(m.presets) - 1
	}
	for i := at; i >= 1; i-- {
		q := m.presets[i]
		if q == nil || q.Key != p.Key || q.H != p.H || q.S != p.S || q.L != p.L {
			continue
		}
		if (q.B == nil) != (p.B == nil) || (q.B != nil && *q.B != *p.B) {
			continue
		}
		return i
	}
	return -1
}

func (m *Model) activateCursor() {
	if !m.cursorActive {
		return
	}
	switch m.cursorSection {
	case secRoom:
		m.toggleRoomList()
	case secPower:
		idx := m.cursorIndex
		m.edit(func() { m.setPower(idx == 0) })
	case secPreset:
		if m.presetAt(m.cursorIndex) != nil {
			i := m.cursorIndex
			if m.selected != i || !m.on {
				m.edit(func() { m.applyPreset(i) })
			}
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

// ---- Rooms ----

func (m *Model) toggleRoomList() {
	m.roomOpen = !m.roomOpen
	if m.roomOpen {
		m.roomIndex = 0
		for i, r := range m.rooms {
			if r == m.room {
				m.roomIndex = i
			}
		}
	}
}

// setRoom changes rooms as one undo step and reads the new room's lights.
func (m *Model) setRoom(name string) tea.Cmd {
	if name == "" || name == m.room {
		return nil
	}
	m.edit(func() { m.switchRoom(name) })
	m.reading = true
	return m.readCmd(true)
}

// switchRoom shows another room's presets, recording and saving nothing.
func (m *Model) switchRoom(name string) {
	if m.byRoom == nil {
		m.byRoom = map[string]RoomPresets{}
	}
	m.byRoom[m.room] = RoomPresets{Presets: m.presets, DefaultKey: m.defaultKey}
	m.enterRoom(name) // sends the old room's pending edits first
	next := m.byRoom[name]
	delete(m.byRoom, name)
	m.presets = normalizePresets(next.Presets)
	m.defaultKey = next.DefaultKey
	if m.cursorSection == secPreset && m.cursorIndex >= len(m.presets) {
		m.cursorIndex = len(m.presets) - 1
	}
}

// enterRoom forgets the bridge state of the room left: its edits, and the
// send it may still have in flight. What is shown stays until the new room
// is read, which the caller asks for.
func (m *Model) enterRoom(name string) {
	if m.unsent() {
		// Edits still inside the debounce go to the room they were made in:
		// now, or when the send already in flight ends.
		if m.inFlight {
			m.parting = append(m.parting, roomEdit{m.room, m.want})
		} else {
			m.flush = m.send()
		}
	}
	m.room = name
	m.observed = m.want.over(m.observed)
	m.want = partial{}
	m.editGen++
	// confirmedAt is kept: it guards the bridge's lag after the last send,
	// which a bounce back into that room must still respect.
	m.sendQueued = false
	m.sendRetries = 0
	m.selected = -1
	m.wantFull = true
	m.show()
}

// roomEdit is a room's unsent edits, kept when the room is left during a
// send.
type roomEdit struct {
	room string
	want partial
}

// isDefaultMirek reports whether a light's colour temperature is the
// default preset's; the bridge may land a step or two away.
func isDefaultMirek(mirek int) bool {
	return mirek > 0 && mirek >= defaultMirek-5 && mirek <= defaultMirek+5
}

// ---- Bridge I/O ----

func (m *Model) scheduleSend() tea.Cmd { return m.scheduleSendAfter(120 * time.Millisecond) }

func (m *Model) scheduleSendAfter(d time.Duration) tea.Cmd {
	m.sendSeq++
	seq := m.sendSeq
	return tea.Tick(d, func(time.Time) tea.Msg { return debounceMsg(seq) })
}

const (
	sendSpacing    = 250 * time.Millisecond // between consecutive sends
	sendRetryDelay = 500 * time.Millisecond // before the one retry of a failed send
)

// send carries want to the bridge. want stays until the bridge confirms
// it, so what is shown never falls back to the old state in between. Off
// goes alone: colour and brightness with it would turn the lights back on,
// so they stay in want for the next On.
func (m *Model) send() tea.Cmd {
	if !m.unsent() {
		return nil
	}
	if m.bridge == nil {
		m.observed = m.want.over(m.observed)
		m.want = partial{}
		m.show()
		return nil
	}
	if m.inFlight {
		m.sendQueued = true
		return nil
	}
	m.sentGen = m.editGen
	return m.sendTo(m.room, m.want)
}

// sendTo starts a send of w to a room. The caller records what it means
// for want; for the room shown that is sentGen, for a room left nothing.
func (m *Model) sendTo(room string, w partial) tea.Cmd {
	o := SetOpts{}
	carried := w
	if w.power && !w.on {
		o.Off = true
		carried = partial{power: true}
	} else {
		if w.colour {
			if w.white {
				o.Mirek = defaultMirek
			} else {
				c := hslToRGB(w.hue, w.sat, w.light)
				o.Colour = &c
			}
		}
		if w.bright {
			o.Brightness = w.brightness
		}
	}
	m.sent, m.sentRoom, m.sentOpts = carried, room, o
	m.inFlight = true
	bridge := m.bridge
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
		defer cancel()
		return sentMsg{err: bridge.Set(ctx, room, o)}
	}
}

// readCmd reads the room. A full read asked for while another read is in
// flight is remembered and done by the next read. Each reply carries what
// it needs to be judged stale: its room and the send generation it saw.
func (m *Model) readCmd(full bool) tea.Cmd {
	m.wantFull = m.wantFull || full
	if m.bridge == nil || m.readInFlight {
		return nil
	}
	m.readInFlight = true
	bridge, room, f, gen := m.bridge, m.room, m.wantFull, m.writeGen
	started := time.Now()
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
		defer cancel()
		st, err := bridge.Read(ctx, room, f)
		return readMsg{room: room, gen: gen, started: started, st: st, err: err, full: f}
	}
}

// current reports whether a reply describes the room as it is now: the
// room shown, no send confirmed since the read began, and begun long
// enough after the last confirmed send for the bridge to report it.
func (m *Model) current(msg readMsg) bool {
	return msg.room == m.room && msg.gen == m.writeGen &&
		(m.confirmedAt.IsZero() || msg.started.After(m.confirmedAt.Add(settleAfterSend)))
}

// roundTrip is l's colour as the bridge would report it back.
func roundTrip(l lights) lights {
	x, y := rgbToXY(hslToRGB(l.hue, l.sat, l.light))
	l.hue, l.sat, l.light = rgbToHSL(xyToRGB(x, y, 1))
	return l
}

func sameColour(h, s, l float64, o lights) bool {
	dh := abs(h - o.hue)
	if 360-dh < dh {
		dh = 360 - dh
	}
	return (dh <= 1.5 || s < 0.02) && abs(s-o.sat) <= 0.02 && abs(l-o.light) <= 0.02
}

// rereadCmd tries a full read again once sends have settled.
func (m *Model) rereadCmd() tea.Cmd {
	m.readRetry++
	seq := m.readRetry
	return tea.Tick(settleAfterSend, func(time.Time) tea.Msg { return rereadMsg(seq) })
}

func (m *Model) roomsCmd() tea.Cmd {
	if m.bridge == nil {
		return nil
	}
	bridge := m.bridge
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
		defer cancel()
		names, err := bridge.Rooms(ctx)
		return roomsMsg{names: names, err: err}
	}
}

func (m *Model) settleCmd() tea.Cmd {
	m.nudgeSeq++
	seq := m.nudgeSeq
	return tea.Tick(700*time.Millisecond, func(time.Time) tea.Msg { return settleMsg(seq) })
}

// ---- Update ----

func (m Model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	mm, cmd := m.update(msg)
	nm, ok := mm.(Model)
	if ok && nm.flush != nil {
		// A room switch inside a handler sent the old room's edits first.
		cmd, nm.flush = tea.Batch(nm.flush, cmd), nil
		return nm, cmd
	}
	return mm, cmd
}

func (m Model) update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.width, m.height = msg.Width, msg.Height
		return m, nil
	case startMsg:
		return m, tea.Batch(m.readCmd(true), m.roomsCmd())
	case tickMsg:
		return m.onTick()
	case debounceMsg:
		if int(msg) != m.sendSeq {
			return m, nil
		}
		return m, m.send()
	case settleMsg:
		if int(msg) == m.nudgeSeq {
			m.endEdit()
		}
		return m, nil
	case sentMsg:
		return m.onSent(msg)
	case rereadMsg:
		if int(msg) == m.readRetry && m.wantFull {
			return m, m.readCmd(true)
		}
		return m, nil
	case readMsg:
		return m.onRead(msg)
	case roomsMsg:
		if msg.err == nil && len(msg.names) > 0 {
			m.rooms = msg.names
			found := false
			for _, r := range m.rooms {
				if r == m.room {
					found = true
				}
			}
			if !found {
				m.rooms = append([]string{m.room}, m.rooms...)
			}
		}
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

// onSent takes the bridge's answer to a send. On success the bridge now
// has what was sent, so observed takes it, and want is clear unless an
// edit came in meanwhile, in which case the queued send carries it all.
func (m Model) onSent(msg sentMsg) (tea.Model, tea.Cmd) {
	m.inFlight = false
	m.unreachable = msg.err != nil
	if msg.err != nil {
		m.status = "bridge: " + msg.err.Error()
		// The bridge did not take it. Nothing on it changed, so reads in
		// flight stay current. With nothing edited since, try once more
		// after a pause; then drop what was sent, so the display shows what
		// the bridge has. An edit made since is carried by the queued send,
		// and another room's edits are not touched.
		if m.sentRoom == m.room && m.editGen == m.sentGen {
			if m.sendRetries < 1 {
				m.sendRetries++
				m.editGen++ // unsent again
				m.scheduledGen = m.editGen
				return m, m.scheduleSendAfter(sendRetryDelay)
			}
			m.sendRetries = 0
			m.want = m.want.without(m.sent)
			m.show()
			m.selected = m.findPreset(m.hue, m.sat, m.light) // the preset it tried is not on
		}
	} else {
		m.status = ""
		m.writeGen++
		m.confirmedAt = time.Now()
		m.sendRetries = 0
		if m.sentRoom == m.room {
			m.observed = m.sent.over(m.observed)
			if m.editGen == m.sentGen {
				m.want = m.want.without(m.sent)
			}
			m.show()
		}
	}
	if len(m.parting) > 0 {
		// A room left while a send was out still has edits to send.
		e := m.parting[0]
		m.parting = append([]roomEdit(nil), m.parting[1:]...)
		return m, m.sendTo(e.room, e.want)
	}
	if m.quitting {
		if m.unsent() {
			return m, tea.Sequence(m.send(), tea.Quit)
		}
		return m, tea.Quit
	}
	if m.sendQueued {
		// Paced: the bridge rate-limits grouped-light writes.
		m.sendQueued = false
		m.scheduledGen = m.editGen
		return m, m.scheduleSendAfter(sendSpacing)
	}
	return m, nil
}

// onRead takes a reading of the room. It writes only observed, so it can
// never take an edit away, and only when it describes the room as it is
// now; what is shown follows through show().
func (m Model) onRead(msg readMsg) (tea.Model, tea.Cmd) {
	m.readInFlight = false
	if msg.room != m.room {
		// The picker moved on; read where it is now.
		return m, m.readCmd(m.wantFull)
	}
	m.reading = false
	if msg.err != nil {
		m.unreachable = true
		m.status = "bridge: " + msg.err.Error()
		if m.wantFull {
			return m, m.rereadCmd()
		}
		return m, nil
	}
	m.unreachable = false
	m.status = ""
	if !m.current(msg) {
		// A send got in while the read was out; the reading may predate it.
		if m.wantFull {
			return m, m.rereadCmd()
		}
		return m, nil
	}
	m.observed.on = msg.st.On
	if msg.st.Brightness > 0 {
		m.observed.brightness = int(clamp(float64(msg.st.Brightness), 1, 100))
	}
	if msg.full {
		if isDefaultMirek(msg.st.Mirek) {
			// The lights are at the default preset's temperature: show its
			// colour exactly, whatever xy the bridge renders it as.
			d := m.presetAt(0)
			m.observed.hue, m.observed.sat, m.observed.light, m.observed.white = d.H, d.S, d.L, true
		} else if msg.st.HasXY {
			h, s, l := rgbToHSL(xyToRGB(msg.st.X, msg.st.Y, 1))
			// The bridge's gamut moves a colour a little on the way back,
			// so a reading that is just observed's own round trip is not a
			// change; keeping observed exact stops the sliders drifting.
			if m.observed.white || !sameColour(h, s, l, roundTrip(m.observed)) {
				m.observed.hue, m.observed.sat, m.observed.light, m.observed.white = h, s, l, false
			}
		}
		m.wantFull = false // the colour is current, or the room has none
	}
	before := lights{m.hue, m.sat, m.light, m.white, m.brightness, m.on}
	m.show()
	if (lights{m.hue, m.sat, m.light, m.white, m.brightness, m.on}) != before || (msg.full && m.selected < 0) {
		// Presets match on brightness too, so a change made elsewhere can
		// select or deselect one; and a room just entered has none yet.
		m.selected = m.findPreset(m.hue, m.sat, m.light)
	}
	if m.wantFull && !msg.full {
		return m, m.readCmd(true) // asked for while a partial read was out
	}
	return m, nil
}

func (m Model) onTick() (tea.Model, tea.Cmd) {
	m.tick++
	var cmds []tea.Cmd
	cmds = append(cmds, tickCmd())
	// The panel may have written the shared file; take its changes.
	if fi, err := os.Stat(m.statePath); err == nil && !fi.ModTime().Equal(m.fileMod) {
		m.fileMod = fi.ModTime()
		if st, err := loadStateFile(m.statePath); err == nil {
			oldRoom := m.room
			m.applyFile(st)
			m.selected = m.findPreset(m.hue, m.sat, m.light)
			if m.room != oldRoom {
				m.reading = true
				cmds = append(cmds, m.readCmd(true))
			}
		}
	}
	if m.tick%5 == 0 {
		// Colour too every half minute, so changes made elsewhere show.
		cmds = append(cmds, m.readCmd(m.tick%30 == 0))
	}
	return m, tea.Batch(cmds...)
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
			if m.roomIndex < len(m.rooms)-1 {
				m.roomIndex++
			}
		case "enter", " ":
			m.roomOpen = false
			if m.roomIndex >= 0 && m.roomIndex < len(m.rooms) {
				return m, m.setRoom(m.rooms[m.roomIndex])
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
		return m, m.undo()
	case "ctrl+y":
		m.cancelKeyAssign()
		return m, m.redo()
	}
	if m.awaitingKey {
		// Whatever follows the dot ends the wait; only a plain printable
		// character becomes the key, anything else is a no-op.
		t := ""
		if msg.Type == tea.KeyRunes && len(msg.Runes) == 1 && !msg.Alt {
			t = string(msg.Runes)
		}
		m.finishKeyAssign(t)
		return m, m.scheduleSend()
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
		if m.cursorSection == secSlider && dx != 0 {
			return m, tea.Batch(m.scheduleSend(), m.settleCmd())
		}
		return m, nil
	case "enter", " ":
		m.activateCursor()
		return m, m.scheduleSend()
	case "delete", "backspace":
		m.deleteAtCursor()
		return m, nil
	case "tab", "shift+tab":
		return m, nil
	}
	if msg.Type == tea.KeyRunes && len(msg.Runes) == 1 && !msg.Alt {
		t := string(msg.Runes)
		if allowedKey(t) && m.pressKey(t) {
			return m, m.scheduleSend()
		}
	}
	return m, nil
}

func (m Model) statusLine() string {
	switch {
	case m.bridgeErr != "":
		return m.bridgeErr
	case m.awaitingKey:
		return "Press a key for the preset (. clears)"
	case m.status != "":
		return m.status
	case m.unreachable:
		return "Hue bridge unreachable"
	case m.reading:
		return "Reading the room…"
	}
	return fmt.Sprintf("%s · %d%%", strings.ToUpper(hexOf(hslToRGB(m.hue, m.sat, m.light))), m.brightness)
}
