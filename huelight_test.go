package main

import (
	"encoding/json"
	"errors"
	"math"
	"os"
	"runtime/debug"
	"strings"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/x/ansi"
)

func near(a, b, eps float64) bool { return math.Abs(a-b) <= eps }

func TestHSLRoundTrip(t *testing.T) {
	for _, c := range []struct{ h, s, l float64 }{{0, 1, 0.5}, {275, 1, 0.25}, {39, 1, 0.74}, {200, 0.5, 0.3}} {
		h, s, l := rgbToHSL(hslToRGB(c.h, c.s, c.l))
		if !near(h, c.h, 0.01) || !near(s, c.s, 0.001) || !near(l, c.l, 0.001) {
			t.Errorf("round trip %v -> %v %v %v", c, h, s, l)
		}
	}
	if hexOf(hslToRGB(39, 1, 0.74)) != "#ffd17a" {
		t.Errorf("default preset hex = %s", hexOf(hslToRGB(39, 1, 0.74)))
	}
}

func TestXY(t *testing.T) {
	// Indigo out to the bridge and back lands near where it started.
	in := hslToRGB(275, 1, 0.25)
	x, y := rgbToXY(in)
	out := xyToRGB(x, y, 1)
	h, s, _ := rgbToHSL(out)
	// The two conversions use different matrices (Hue's wide gamut on the way
	// back), so a dozen degrees of drift is expected; the panel shows the same.
	if !near(h, 275, 15) || s < 0.8 {
		t.Errorf("indigo came back as h=%.1f s=%.2f", h, s)
	}
}

func TestNormalizePresets(t *testing.T) {
	p := &Preset{H: 1, S: 1, L: 0.5}
	// A full first row grows a second; an empty later row goes away.
	got := normalizePresets([]*Preset{nil, p, p, p, p, p})
	if len(got) != 12 {
		t.Fatalf("full row should grow: %d slots", len(got))
	}
	// An empty middle row goes away and the rows after it move up.
	got = normalizePresets([]*Preset{nil, p, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, p})
	if len(got) != 12 || got[8] == nil {
		t.Fatalf("rows: %d, slot 8 nil=%v", len(got), got[8] == nil)
	}
	got = normalizePresets([]*Preset{nil, p, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil})
	if len(got) != 6 {
		t.Fatalf("empty second row should go: %d", len(got))
	}
	if got[0] != nil {
		t.Fatal("slot 0 must stay empty in the file")
	}
}

func TestSnapshotFormat(t *testing.T) {
	var full Snapshot
	src := `{"presets":[null,{"h":275,"s":1,"l":0.25,"key":"p"}],"defaultKey":"n","h":30,"s":0.2,"l":0.9,"brightness":100,"on":true}`
	if err := json.Unmarshal([]byte(src), &full); err != nil {
		t.Fatal(err)
	}
	if *full.DefaultKey != "n" || *full.Brightness != 100 || !*full.On || full.Presets[1].B != nil || len(full.Presets) != 6 {
		t.Fatalf("full: %+v", full)
	}
	out, _ := json.Marshal(Preset{H: 1, S: 1, L: 0.5, Key: "k", B: intp(33)})
	if string(out) != `{"h":1,"s":1,"l":0.5,"key":"k","b":33}` {
		t.Fatalf("preset json: %s", out)
	}
}

func TestResolveVersion(t *testing.T) {
	mod := &debug.BuildInfo{Main: debug.Module{Version: "v0.1.5-2"}}
	if got := resolveVersion("0.1.7-1", mod, true); got != "0.1.7-1" {
		t.Fatalf("ldflag should win: %s", got)
	}
	if got := resolveVersion("dev", mod, true); got != "0.1.5-2" {
		t.Fatalf("module version should fill in, without the v: %s", got)
	}
	devel := &debug.BuildInfo{Main: debug.Module{Version: "(devel)"}}
	if got := resolveVersion("dev", devel, true); got != "dev" {
		t.Fatalf("(devel) is not a version: %s", got)
	}
	if got := resolveVersion("dev", nil, false); got != "dev" {
		t.Fatalf("no build info: %s", got)
	}
}

// loopback wires a picker straight to a state machine: a command is
// applied at once, and the test hands the state back with sync.
type loopback struct {
	e  *machine
	id int // the last command's id, echoed by the next sync
}

func (l *loopback) send(c Command) { l.id = c.ID; l.e.apply(c) }

// picker is a terminal picker on a loopback state machine with no bridge,
// so edits confirm themselves.
type picker struct {
	m Model
	e *machine
	l *loopback
}

func newPicker(t *testing.T) *picker {
	t.Helper()
	e := fresh()
	e.bridge = nil
	e.statePath = t.TempDir() + "/p.json"
	e.observed = lights{hue: 200, sat: 1, light: 0.5, brightness: 60, on: true}
	e.show()
	e.presets = normalizePresets(nil)
	e.rooms = []string{"Basement", "Kitchen"}
	p := &picker{e: e, l: &loopback{e: e}, m: newModel(nil, "", RGB{0.1, 0.1, 0.1}, false)}
	p.m.link = p.l
	p.m.width, p.m.height = 80, 50
	p.sync()
	return p
}

// sync fires the machine's timers (debounces and settles) and delivers
// its state to the picker, as the daemon would.
func (p *picker) sync() {
	rec(p.e).fire(p.e)
	st := p.e.state()
	st.Reply, p.l.id = p.l.id, 0
	mm, _ := p.m.Update(stateMsg{st: st})
	p.m = mm.(Model)
}

// do runs an input on the picker and syncs.
func (p *picker) do(f func(m *Model)) {
	f(&p.m)
	p.sync()
}

func (p *picker) key(k string) {
	var msg tea.KeyMsg
	switch k {
	case "enter":
		msg = tea.KeyMsg{Type: tea.KeyEnter}
	case "esc":
		msg = tea.KeyMsg{Type: tea.KeyEsc}
	default:
		msg = tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune(k)}
	}
	mm, _ := p.m.Update(msg)
	p.m = mm.(Model)
	p.sync()
}

func TestViewShape(t *testing.T) {
	p := newPicker(t)
	p.e.presets = normalizePresets([]*Preset{nil, {H: 275, S: 1, L: 0.25, Key: "p", B: intp(40)}})
	p.sync()
	m := p.m
	v := ansi.Strip(m.View())
	lines := strings.Split(v, "\n")
	L := m.layout()
	if len(lines) != L.lines+2 {
		t.Fatalf("view has %d lines, layout says %d", len(lines), L.lines+2)
	}
	for i, l := range lines {
		if w := ansi.StringWidth(l); w != contentW+2*padX {
			t.Errorf("line %d width %d: %q", i, w, l)
		}
	}
	if !strings.Contains(v, "▾ Basement") || !strings.Contains(v, "#00AAFF") || !strings.Contains(v, "Presets") {
		t.Errorf("missing pieces in\n%s", v)
	}
	// While the first reading is out, the picker says so.
	p.e.reading = true
	p.sync()
	if v := ansi.Strip(p.m.View()); !strings.Contains(v, "reading") {
		t.Errorf("a reading picker should say so:\n%s", v)
	}
	// Before the daemon answers, the picker says so; -room is asked for
	// once it has.
	e2 := fresh()
	m2 := newModel(nil, "Kitchen", RGB{}, false)
	m2.link = &loopback{e: e2}
	m2.width, m2.height = 80, 50
	if v := ansi.Strip(m2.View()); !strings.Contains(v, "Connecting") {
		t.Errorf("unconnected picker should say so:\n%s", v)
	}
	mm2, _ := m2.Update(linkMsg{err: errors.New("no socket")})
	if v := ansi.Strip(mm2.(Model).View()); !strings.Contains(v, "Cannot reach the huelight daemon") {
		t.Errorf("an unreachable daemon should show:\n%s", v)
	}
	e2.rooms = []string{"Basement", "Kitchen"}
	m2.Update(stateMsg{st: e2.state()})
	if e2.room != "Kitchen" {
		t.Errorf("-room should switch the daemon's room once it answers: %s", e2.room)
	}
}

func TestKeyboardFlow(t *testing.T) {
	p := newPicker(t)
	// Down to the presets, right to slot 1, Space saves the swatch with its brightness.
	p.do(func(m *Model) { m.moveCursor(0, 1, false) }) // activates
	for i := 0; i < 6; i++ {
		p.do(func(m *Model) { m.moveCursor(0, 1, false) })
	}
	if p.m.cursorSection != secPreset || p.m.cursorIndex != 0 {
		t.Fatalf("cursor %v:%d", p.m.cursorSection, p.m.cursorIndex)
	}
	p.do(func(m *Model) { m.moveCursor(1, 0, false) })
	p.do(func(m *Model) { m.activateCursor() })
	pr := p.m.st.Presets[1]
	if pr == nil || *pr.B != 60 || p.m.st.Selected != 1 {
		t.Fatalf("saved %+v selected %d", pr, p.m.st.Selected)
	}
	// Dot then k assigns; k is idempotent; dot dot clears; undo brings it back.
	p.key(".")
	p.key("k")
	if p.m.keyFor(1) != "k" {
		t.Fatalf("key %q", p.m.keyFor(1))
	}
	before := len(p.e.undoStack)
	p.key("k")
	if len(p.e.undoStack) != before {
		t.Fatal("pressing the key of the selected preset should not add a step")
	}
	p.key(".")
	p.key(".")
	if p.m.keyFor(1) != "" {
		t.Fatal("dot dot should clear")
	}
	p.do(func(m *Model) { m.send(Command{Cmd: cmdUndo}) })
	if p.m.keyFor(1) != "k" || p.m.st.Presets[1].B == nil {
		t.Fatalf("undo lost key or brightness: %+v", p.m.st.Presets[1])
	}
	// Brightness change deselects; the preset restores it.
	p.do(func(m *Model) { m.setBrightness(90) })
	if p.m.st.Selected != -1 {
		t.Fatal("brightness change should deselect")
	}
	p.key("k")
	if p.m.st.Brightness != 60 || p.m.st.Selected != 1 {
		t.Fatalf("preset should restore brightness: %d sel %d", p.m.st.Brightness, p.m.st.Selected)
	}
	// The room list: Enter opens it, Down and Enter pick Kitchen.
	p.do(func(m *Model) { m.pointAt(secRoom, 0); m.activateCursor() })
	if !p.m.roomOpen {
		t.Fatal("Enter on the room should open the list")
	}
	mm, _ := p.m.Update(tea.KeyMsg{Type: tea.KeyDown})
	p.m = mm.(Model)
	p.key("enter")
	if p.m.st.Room != "Kitchen" || p.m.roomOpen {
		t.Fatalf("room list pick: room=%q open=%v", p.m.st.Room, p.m.roomOpen)
	}
	st, err := loadStateFile(p.e.statePath)
	if err != nil || st.Rooms["Basement"].Presets[1].Key != "k" || st.Room != "Kitchen" {
		t.Fatalf("file: %v %+v", err, st)
	}
}

func TestArrowsStepFromTheShownValue(t *testing.T) {
	p := newPicker(t)
	p.m.pointAt(secSlider, 3)
	p.do(func(m *Model) { m.moveCursor(1, 0, false) })
	p.do(func(m *Model) { m.moveCursor(1, 0, false) })
	if p.m.st.Brightness != 62 {
		t.Fatalf("two arrow presses from 60 gave %d", p.m.st.Brightness)
	}
}

func TestASecondShiftWaitsForTheFirstToLand(t *testing.T) {
	// Two Shift+Right presses before the daemon answers: the second would
	// be computed from the old grid (and swap the preset back), so it is
	// dropped; one after the answer moves on.
	p := newPicker(t)
	p.e.presets = normalizePresets([]*Preset{nil, {H: 100, S: 1, L: 0.5}, {H: 200, S: 1, L: 0.5}})
	p.sync()
	p.m.cursorActive, p.m.cursorSection, p.m.cursorIndex = true, secPreset, 1
	p.do(func(m *Model) {
		m.shiftPreset(1, 0)
		m.shiftPreset(1, 0)
	})
	if p.m.cursorIndex != 2 || p.m.presetAt(2).H != 100 || p.m.presetAt(1).H != 200 {
		t.Fatalf("after two quick shifts: cursor=%d slot1=%v slot2=%v", p.m.cursorIndex, p.m.presetAt(1), p.m.presetAt(2))
	}
	p.do(func(m *Model) { m.shiftPreset(1, 0) })
	if p.m.cursorIndex != 3 || p.m.presetAt(3).H != 100 {
		t.Fatalf("a shift after the answer should move on: cursor=%d slot3=%v", p.m.cursorIndex, p.m.presetAt(3))
	}
	// A state that was already on its way when the move was sent is not
	// its answer: the cursor waits for the state carrying the move's id.
	p.m.shiftPreset(1, 0) // slot 3 -> 4; the loopback has applied it
	stale := p.e.state()
	stale.Reply = 0
	mm, _ := p.m.Update(stateMsg{st: stale})
	p.m = mm.(Model)
	if p.m.follow == nil || p.m.cursorIndex != 3 {
		t.Fatalf("an unrelated state should not end the follow: follow=%v cursor=%d", p.m.follow != nil, p.m.cursorIndex)
	}
	p.sync() // the answer
	if p.m.follow != nil || p.m.cursorIndex != 4 {
		t.Fatalf("the answer should land the cursor: follow=%v cursor=%d", p.m.follow != nil, p.m.cursorIndex)
	}
	// The connection dropping (or coming back) ends the wait: the answer
	// is not coming on the new one.
	p.m.shiftPreset(1, 0)
	mm, _ = p.m.Update(linkMsg{})
	if p.m = mm.(Model); p.m.follow != nil {
		t.Fatal("a new connection should clear the follow")
	}
}

func TestShiftPresetCursorFollowsRowCollapse(t *testing.T) {
	p := newPicker(t)
	ps := make([]*Preset, 18)
	ps[7] = &Preset{H: 100, S: 1, L: 0.5}
	ps[12] = &Preset{H: 200, S: 1, L: 0.5}
	p.e.presets = normalizePresets(ps)
	p.sync()
	p.m.cursorActive, p.m.cursorSection, p.m.cursorIndex = true, secPreset, 7
	p.do(func(m *Model) { m.shiftPreset(0, 1) })
	if pr := p.m.presetAt(p.m.cursorIndex); pr == nil || pr.H != 100 {
		t.Fatalf("cursor left the moved preset: index=%d of %d", p.m.cursorIndex, len(p.m.st.Presets))
	}
}

func TestSetupFlow(t *testing.T) {
	// The key goes where the CLI would write it when nothing exists yet.
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", "")
	if _, _, err := loadOpenHueConfig(); !errors.Is(err, errNoConfig) {
		t.Fatalf("missing config should be errNoConfig, got %v", err)
	}
	path, err := saveOpenHueConfig("10.0.0.9", "abc")
	if err != nil || path != home+"/.openhue/config.yaml" {
		t.Fatalf("save: %v %s", err, path)
	}
	ip, key, err := loadOpenHueConfig()
	if err != nil || ip != "10.0.0.9" || key != "abc" {
		t.Fatalf("load after save: %v %s %s", err, ip, key)
	}
	// With XDG_CONFIG_HOME set, a new file goes under it.
	xdg := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", xdg)
	os.Remove(path)
	if p, _ := saveOpenHueConfig("10.0.0.9", "abc"); p != xdg+"/openhue/config.yaml" {
		t.Fatalf("xdg path: %s", p)
	}

	// A daemon without a bridge puts the picker into setup and has it pair.
	e := fresh()
	e.bridge, e.unpaired = nil, true
	e.statePath = t.TempDir() + "/p.json"
	m := newModel(nil, "", RGB{}, false)
	m.link = &loopback{e: e}
	m.width, m.height = 80, 50
	var mm tea.Model
	mm, _ = m.Update(stateMsg{st: e.state()})
	m = mm.(Model)
	if m.setup == nil || e.pairing.phase != pairDiscovering {
		t.Fatalf("an unpaired daemon should start setup and pairing: setup=%v pairing=%+v", m.setup != nil, e.pairing)
	}
	// Nothing answers: the screen asks for an address. Typing one and
	// Enter pairs with it; Esc stops that.
	e.handle(discoverMsg{seq: e.pairing.seq, err: errors.New("none")})
	mm, _ = m.Update(stateMsg{st: e.state()})
	if v := ansi.Strip(mm.(Model).View()); !strings.Contains(v, "No bridge answered") {
		t.Fatalf("setup view:\n%s", v)
	}
	for _, r := range "10.0.0.161x" {
		mm, _ = mm.(Model).Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{r}})
	}
	mm, _ = mm.(Model).Update(tea.KeyMsg{Type: tea.KeyBackspace})
	if got := mm.(Model).setup.ip; got != "10.0.0.161" {
		t.Fatalf("address field: %q", got)
	}
	mm, _ = mm.(Model).Update(tea.KeyMsg{Type: tea.KeyEnter})
	if e.pairing.phase != pairButton || e.pairing.ip != "10.0.0.161" {
		t.Fatalf("Enter should start pairing with the address: %+v", e.pairing)
	}
	mm, _ = mm.(Model).Update(stateMsg{st: e.state()})
	v := ansi.Strip(mm.(Model).View())
	if !strings.Contains(v, setupTitle) || !strings.Contains(v, "10.0.0.161") || !strings.Contains(v, "link button") {
		t.Fatalf("setup view:\n%s", v)
	}
	mm, _ = mm.(Model).Update(tea.KeyMsg{Type: tea.KeyEsc})
	stopped := e.pairing.seq
	mm, _ = mm.(Model).Update(stateMsg{st: e.state()})
	if e.pairing.phase != "" || mm.(Model).setup == nil {
		t.Fatalf("Esc should stop pairing and stay in setup: %+v", e.pairing)
	}
	// A late reply from the stopped run is ignored; Enter tries again and
	// the key pairs: the daemon saves the configuration, opens the bridge
	// and reads, and the picker leaves setup with a note saying where the
	// key went, until that reading lands.
	e.handle(pairMsg{seq: stopped, key: "k"})
	if e.bridge != nil {
		t.Fatal("a stale pairing reply must not pair")
	}
	mm, _ = mm.(Model).Update(tea.KeyMsg{Type: tea.KeyEnter})
	e.handle(pairMsg{seq: e.pairing.seq, key: "newkey"})
	if _, key, err := loadOpenHueConfig(); err != nil || key != "newkey" {
		t.Fatalf("configuration after pairing: %v %q", err, key)
	}
	if e.unpaired || e.bridge == nil || !e.reading || rec(e).roomLists != 1 || !e.readInFlight {
		t.Fatalf("after pairing: unpaired=%v bridge=%v reading=%v rooms=%d", e.unpaired, e.bridge != nil, e.reading, rec(e).roomLists)
	}
	mm, _ = mm.(Model).Update(stateMsg{st: e.state()})
	m = mm.(Model)
	if m.setup != nil {
		t.Fatalf("pairing should finish setup: %+v", m.setup)
	}
	if v := ansi.Strip(m.View()); !strings.Contains(v, "Paired; configuration saved in") {
		t.Fatalf("the note should show:\n%s", v)
	}
	req := rec(e).lastRead()
	e.handle(readMsg{b: e.bridge, room: req.room, gen: req.gen, started: time.Now(), st: RoomState{On: true, Brightness: 50}, full: true})
	mm, _ = m.Update(stateMsg{st: e.state()})
	if m = mm.(Model); m.note != "" || m.st.Reading {
		t.Fatalf("the note should clear once the reading lands: note=%q reading=%v", m.note, m.st.Reading)
	}

	// Started with -setup on a daemon that has a bridge, the picker
	// connects at once and has the daemon pair again. The first state,
	// from before pairing began, says the bridge is fine; that must not
	// end setup.
	e2 := fresh()
	dialed := 0
	m = newModel(func() link { dialed++; return &loopback{e: e2} }, "", RGB{}, true)
	mm, _ = m.Update(startMsg{})
	mm, _ = mm.(Model).Update(stateMsg{st: e2.state()})
	m = mm.(Model)
	if dialed != 1 || m.setup == nil || e2.pairing.phase != pairDiscovering {
		t.Fatalf("-setup: dialed=%d setup=%v pairing=%+v", dialed, m.setup != nil, e2.pairing)
	}
	e2.handle(discoverMsg{seq: e2.pairing.seq, ip: "10.0.0.9"})
	mm, _ = m.Update(stateMsg{st: e2.state()})
	e2.handle(pairMsg{seq: e2.pairing.seq, key: "k2"})
	mm, _ = mm.(Model).Update(stateMsg{st: e2.state()})
	if m = mm.(Model); m.setup != nil || !e2.reading {
		t.Fatalf("pairing should finish: setup=%+v reading=%v", m.setup, e2.reading)
	}
	// A picker opening while another one is already pairing follows that
	// run rather than starting its own.
	e3 := fresh()
	e3.bridge, e3.unpaired = nil, true
	e3.apply(Command{Cmd: cmdPair, Bridge: "10.0.0.9"})
	run := e3.pairing.seq
	m3 := newModel(nil, "", RGB{}, false)
	m3.link = &loopback{e: e3}
	mm, _ = m3.Update(stateMsg{st: e3.state()})
	if m3 = mm.(Model); m3.setup == nil || !m3.setup.started || e3.pairing.seq != run || e3.pairing.phase != pairButton {
		t.Fatalf("a run under way should be followed, not restarted: setup=%+v pairing=%+v", m3.setup, e3.pairing)
	}
	e3.handle(pairMsg{seq: run, key: "k3"})
	mm, _ = m3.Update(stateMsg{st: e3.state()})
	if m3 = mm.(Model); m3.setup != nil {
		t.Fatal("the followed run's key should finish setup")
	}

	// A state from before the daemon opened the bridge still says unpaired;
	// it must not send the picker back into setup.
	mm, _ = m.Update(stateMsg{st: State{Presets: normalizePresets(nil), Bridge: bridgeUnpaired}})
	if m = mm.(Model); m.setup != nil {
		t.Fatal("an old unpaired state should not restart setup after pairing")
	}
}

func TestADroppedPresetLeavesTheCursorAtTheTarget(t *testing.T) {
	// Dragging a swatch with the mouse drops it where the pointer is; the
	// cursor stays there even when a row collapses under it. Only the
	// keyboard move follows the preset.
	p := newPicker(t)
	p.e.presets = normalizePresets([]*Preset{nil, {H: 100, S: 1, L: 0.5}})
	p.sync()
	p.m.cursorActive, p.m.cursorSection, p.m.cursorIndex = true, secPreset, 3
	p.do(func(m *Model) { m.movePreset(1, 3, false) })
	if p.m.follow != nil || p.m.cursorIndex != 3 {
		t.Fatalf("mouse move: follow=%v cursor=%d", p.m.follow, p.m.cursorIndex)
	}
}
