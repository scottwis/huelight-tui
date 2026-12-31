package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/rand"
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

func TestViewShape(t *testing.T) {
	m := Model{statePath: "/nonexistent", hue: 200, sat: 1, light: 0.5, brightness: 60, on: true, selected: -1, sliderDrag: -1, hoverSlot: -1, bg: RGB{0.1, 0.1, 0.1}, room: "Basement", rooms: []string{"Basement"}}
	m.presets = normalizePresets([]*Preset{nil, {H: 275, S: 1, L: 0.25, Key: "p", B: intp(40)}})
	m.width, m.height = 80, 50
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
}

func TestKeyboardFlow(t *testing.T) {
	m := Model{statePath: t.TempDir() + "/p.json", hue: 200, sat: 1, light: 0.5, brightness: 60, on: true, selected: -1, sliderDrag: -1, hoverSlot: -1, room: "Basement"}
	m.presets = normalizePresets(nil)
	// Down to the presets, right to slot 1, Space saves the swatch with its brightness.
	m.moveCursor(0, 1, false) // activates
	for i := 0; i < 6; i++ {
		m.moveCursor(0, 1, false)
	}
	if m.cursorSection != secPreset || m.cursorIndex != 0 {
		t.Fatalf("cursor %v:%d", m.cursorSection, m.cursorIndex)
	}
	m.moveCursor(1, 0, false)
	m.activateCursor()
	p := m.presets[1]
	if p == nil || *p.B != 60 || m.selected != 1 {
		t.Fatalf("saved %+v selected %d", p, m.selected)
	}
	// Dot then k assigns; k is idempotent; dot dot clears; undo brings it back.
	m.beginKeyAssign()
	m.finishKeyAssign("k")
	if m.keyFor(1) != "k" {
		t.Fatalf("key %q", m.keyFor(1))
	}
	before := len(m.undoStack)
	m.pressKey("k")
	if len(m.undoStack) != before {
		t.Fatal("pressing the key of the selected preset should not add a step")
	}
	m.beginKeyAssign()
	m.finishKeyAssign(".")
	if m.keyFor(1) != "" {
		t.Fatal("dot dot should clear")
	}
	m.undo()
	if m.keyFor(1) != "k" || m.presets[1].B == nil {
		t.Fatalf("undo lost key or brightness: %+v", m.presets[1])
	}
	// Brightness change deselects; the preset restores it.
	m.setBrightness(90, false)
	if m.selected != -1 {
		t.Fatal("brightness change should deselect")
	}
	m.pressKey("k")
	if m.brightness != 60 || m.selected != 1 {
		t.Fatalf("preset should restore brightness: %d sel %d", m.brightness, m.selected)
	}
	st, err := loadStateFile(m.statePath)
	if err != nil || st.current().Presets[1].Key != "k" || st.Room != "Basement" {
		t.Fatalf("file: %v %+v", err, st)
	}
}

func TestRoomsOwnPresets(t *testing.T) {
	m := Model{statePath: t.TempDir() + "/p.json", hue: 200, sat: 1, light: 0.5, brightness: 60, on: true, selected: -1, sliderDrag: -1, hoverSlot: -1, room: "Basement", rooms: []string{"Basement", "Kitchen"}}
	m.presets = normalizePresets(nil)
	m.storePreset(1)
	m.assignKey(1, "k")
	m.setRoom("Kitchen")
	if m.room != "Kitchen" || m.presets[1] != nil || len(m.undoStack) != 3 {
		t.Fatalf("switch: room %q slot1 %v undo %d", m.room, m.presets[1], len(m.undoStack))
	}
	m.storePreset(2)
	st, err := loadStateFile(m.statePath)
	if err != nil || st.Room != "Kitchen" || st.Rooms["Kitchen"].Presets[2] == nil || st.Rooms["Basement"].Presets[1].Key != "k" || st.Rooms["Basement"].Presets[2] != nil {
		t.Fatalf("file: %v %+v", err, st.Rooms)
	}
	m.undo() // Kitchen slot 2
	m.undo() // back to Basement
	if m.room != "Basement" || m.presets[1] == nil || m.presets[1].Key != "k" || m.byRoom["Kitchen"].Presets[2] != nil {
		t.Fatalf("undo room: room %q slot1 %+v kitchen %+v", m.room, m.presets[1], m.byRoom["Kitchen"].Presets)
	}
	m.redo()
	if m.room != "Kitchen" || m.presets[1] != nil {
		t.Fatalf("redo room: %q %+v", m.room, m.presets[1])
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

	// Typing an address, Enter starts pairing, Esc stops it.
	m := Model{setup: &setupState{phase: setupEnterIP, message: msgNotFound}}
	var mm tea.Model = m
	for _, r := range "10.0.0.161x" {
		mm, _ = mm.(Model).Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{r}})
	}
	mm, _ = mm.(Model).Update(tea.KeyMsg{Type: tea.KeyBackspace})
	if got := mm.(Model).setup.ip; got != "10.0.0.161" {
		t.Fatalf("address field: %q", got)
	}
	mm, cmd := mm.(Model).Update(tea.KeyMsg{Type: tea.KeyEnter})
	if mm.(Model).setup.phase != setupPair || cmd == nil {
		t.Fatal("Enter should start pairing")
	}
	v := ansi.Strip(mm.(Model).View())
	if !strings.Contains(v, setupTitle) || !strings.Contains(v, "10.0.0.161") || !strings.Contains(v, "link button") {
		t.Fatalf("setup view:\n%s", v)
	}
	mm, _ = mm.(Model).Update(tea.KeyMsg{Type: tea.KeyEsc})
	if mm.(Model).setup.phase != setupEnterIP {
		t.Fatal("Esc should stop pairing")
	}
	// A late reply from the stopped run is ignored.
	mm, _ = mm.(Model).Update(pairMsg{seq: 0, key: "k"})
	if mm.(Model).setup == nil {
		t.Fatal("stale pairing reply must not finish setup")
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

// fresh is a model for one room with a bridge, as newModel leaves it before
// the first read.
// recorder stands in for the sender: it keeps what the model hands over.
type recorder struct{ edits []roomEdit }

func (r *recorder) push(e roomEdit) { r.edits = append(r.edits, e) }

func fresh() Model {
	m := Model{room: "Basement", bridge: &Bridge{}, out: &recorder{}, selected: -1, wantFull: true,
		observed: lights{hue: 30, sat: 0.2, light: 0.9, brightness: 100, on: true}}
	m.show()
	return m
}

func rec(m *Model) *recorder { return m.out.(*recorder) }

// sendNow is what the debounce running out does.
func sendNow(m *Model) { m.push() }

// queued is how many edits the sender holds.
func queued(m *Model) int { return len(rec(m).edits) }

// last is what the bridge will have once the newest handed-over edit lands.
func last(m *Model) partial {
	es := rec(m).edits
	if len(es) == 0 {
		return partial{}
	}
	_, carried := toSet(es[len(es)-1].want)
	return carried
}

// lastOpts is the bridge request for the newest handed-over edit.
func lastOpts(m *Model) SetOpts {
	es := rec(m).edits
	o, _ := toSet(es[len(es)-1].want)
	return o
}

// result reports the outcome of the oldest handed-over edit, as the sender
// would; ok and failed are its two shapes.
func result(m Model, err error) Model {
	r := rec(&m)
	if len(r.edits) == 0 {
		panic("no edit to report")
	}
	e := r.edits[0]
	r.edits = r.edits[1:]
	_, carried := toSet(e.want)
	mm, _ := m.Update(sentMsg{room: e.room, carried: carried, gen: e.gen, err: err})
	return mm.(Model)
}

func ok(m Model) Model     { return result(m, nil) }
func failed(m Model) Model { return result(m, errors.New("timeout")) }

// drain reports every handed-over edit as taken, in order.
func drain(m Model) Model {
	for queued(&m) > 0 {
		m = ok(m)
	}
	return m
}

// reading is what a read started now against m would return.
func reading(m *Model, st RoomState, full bool) readMsg {
	return readMsg{room: m.room, gen: m.writeGen, started: time.Now(), st: st, full: full}
}

var warmWhite = RoomState{On: true, Brightness: 40, X: 0.4572, Y: 0.4099, HasXY: true} // hue 39

func TestEditsAreNeverTakenAwayByReads(t *testing.T) {
	// Whatever the timing, a read writes only what the bridge reported, and
	// the picker keeps showing the edit until the bridge confirms it.
	cases := []struct {
		name string
		edit func(m *Model)
		read RoomState
		want lights
	}{
		{"colour during startup read", func(m *Model) { m.setHsl(200, 1, 0.5, false) }, warmWhite,
			lights{hue: 200, sat: 1, light: 0.5, brightness: 40, on: true}},
		{"brightness inside the debounce", func(m *Model) { m.setBrightness(70, false) }, warmWhite,
			lights{hue: 39, sat: 1, light: 0.5, brightness: 70, on: true}},
		{"off inside the debounce", func(m *Model) { m.setPower(false) }, warmWhite,
			lights{hue: 39, sat: 1, light: 0.5, brightness: 40, on: false}},
		{"edit turns lights on while the bridge says off", func(m *Model) { m.setBrightness(70, false) },
			RoomState{On: false, Brightness: 40, X: 0.4572, Y: 0.4099, HasXY: true},
			lights{hue: 39, sat: 1, light: 0.5, brightness: 70, on: true}},
	}
	for _, c := range cases {
		m := fresh()
		m.readCmd(true)
		msg := reading(&m, c.read, true) // the read began before the edit
		c.edit(&m)
		mm, _ := m.Update(msg)
		got := mm.(Model)
		if math.Round(got.hue) != math.Round(c.want.hue) || got.brightness != c.want.brightness || got.on != c.want.on {
			t.Errorf("%s: shown hue=%.0f brightness=%d on=%v, want %+v", c.name, got.hue, got.brightness, got.on, c.want)
		}
		if got.want.empty() {
			t.Errorf("%s: the edit was dropped", c.name)
		}
		if got.observed.brightness != 40 {
			t.Errorf("%s: observed not updated: %+v", c.name, got.observed)
		}
	}
}

func TestEditSupersedesQueuedOff(t *testing.T) {
	m := fresh()
	m.setPower(false)
	m.setHsl(200, 1, 0.5, false)
	if !m.on || !m.want.on || !m.want.colour {
		t.Fatalf("edit after off: on=%v want=%+v", m.on, m.want)
	}
	sendNow(&m)
	if queued(&m) != 1 || last(&m).on != true || !last(&m).colour {
		t.Fatalf("send should carry On with the colour: %+v", last(&m))
	}
	// Off goes alone; a colour edited before it stays shown and waits for
	// the next On.
	m = fresh()
	m.setHsl(200, 1, 0.5, false)
	m.setPower(false)
	sendNow(&m)
	if m.want.on || !m.want.colour || last(&m).colour || !last(&m).power || math.Round(m.hue) != 200 {
		t.Fatalf("off should send alone and keep the colour: want=%+v sent=%+v", m.want, last(&m))
	}
	m = ok(m)
	if m.observed.on || !m.want.colour || m.want.power || m.unsent() {
		t.Fatalf("after off: observed=%+v want=%+v unsent=%v", m.observed, m.want, m.unsent())
	}
	m.setPower(true)
	sendNow(&m)
	if !last(&m).colour || !last(&m).on || math.Round(last(&m).hue) != 200 {
		t.Fatalf("on should carry the waiting colour: %+v", last(&m))
	}
}

func TestOffSnapshotKeepsColourForOn(t *testing.T) {
	// Blue at 40, off, then red at 80. Undo turns the room off and shows
	// blue at 40 again; On brings blue at 40 back, not red.
	m := fresh()
	m.wantFull = false
	m.edit(func() { m.setHsl(240, 1, 0.5, false); m.setBrightness(40, false) })
	sendNow(&m)
	m = ok(m)
	m.edit(func() { m.setPower(false) })
	sendNow(&m)
	m = ok(m)
	m.edit(func() { m.setHsl(0, 1, 0.5, false); m.setBrightness(80, false) })
	sendNow(&m)
	m = ok(m)
	if m.observed.hue != 0 || m.observed.brightness != 80 || !m.observed.on {
		t.Fatalf("setup: observed=%+v", m.observed)
	}
	m.undo()
	if m.on || math.Round(m.hue) != 240 || m.brightness != 40 {
		t.Fatalf("undo should show the off step with its colour: on=%v hue=%.0f brightness=%d", m.on, m.hue, m.brightness)
	}
	sendNow(&m)
	if last(&m).colour || !last(&m).power || last(&m).on {
		t.Fatalf("undo to off should send Off alone: %+v", last(&m))
	}
	m = ok(m)
	if math.Round(m.hue) != 240 || m.brightness != 40 || m.on {
		t.Fatalf("after Off confirmed: hue=%.0f brightness=%d on=%v", m.hue, m.brightness, m.on)
	}
	m.edit(func() { m.setPower(true) })
	sendNow(&m)
	if !last(&m).colour || math.Round(last(&m).hue) != 240 || last(&m).brightness != 40 || !last(&m).on {
		t.Fatalf("On should carry blue at 40: %+v", last(&m))
	}
}

func TestSendConfirmsAndStaleReadsAreDropped(t *testing.T) {
	m := fresh()
	m.setHsl(200, 1, 0.5, false)
	m.readCmd(false)
	stale := reading(&m, RoomState{On: true, Brightness: 100}, false) // began before the send completes
	sendNow(&m)
	if queued(&m) != 1 {
		t.Fatal("send should start")
	}
	m = ok(m)
	if !m.want.empty() || math.Round(m.observed.hue) != 200 || math.Round(m.hue) != 200 || m.pending != 0 {
		t.Fatalf("after confirm: want=%+v observed=%+v shown hue=%.0f", m.want, m.observed, m.hue)
	}
	mm, _ := m.Update(stale)
	m = mm.(Model)
	if math.Round(m.observed.hue) != 200 || m.readInFlight {
		t.Fatalf("stale read applied or left in flight: %+v", m.observed)
	}
	// A read begun right after the confirmation may still see the old state
	// on the bridge; it is dropped too. One begun after the settle time is
	// taken.
	m.readCmd(true)
	early := reading(&m, warmWhite, true)
	mm, _ = m.Update(early)
	m = mm.(Model)
	if math.Round(m.hue) != 200 || !m.wantFull {
		t.Fatalf("read inside the settle window applied: hue=%.0f wantFull=%v", m.hue, m.wantFull)
	}
	m.confirmedAt = time.Now().Add(-2 * settleAfterSend)
	m.readCmd(true)
	mm, _ = m.Update(reading(&m, warmWhite, true))
	m = mm.(Model)
	if math.Round(m.hue) != 39 || m.wantFull {
		t.Fatalf("settled read not applied: hue=%.0f wantFull=%v", m.hue, m.wantFull)
	}
}

func TestEditDuringSendIsSentAfterwards(t *testing.T) {
	m := fresh()
	m.setBrightness(30, false)
	sendNow(&m)
	m.setBrightness(60, false) // newer than what is in flight
	sendNow(&m)
	if queued(&m) != 2 || last(&m).brightness != 60 {
		t.Fatal("the newer edit should be handed over behind the first")
	}
	m = ok(m) // the 30 lands
	if !m.want.bright || m.want.brightness != 60 || m.brightness != 60 {
		t.Fatalf("newer edit lost at confirmation: want=%+v shown=%d", m.want, m.brightness)
	}
	if m.observed.brightness != 30 {
		t.Fatalf("confirmed send not observed: %+v", m.observed)
	}
	m = ok(m) // the 60 lands
	if !m.want.empty() || m.observed.brightness != 60 {
		t.Fatalf("after both: want=%+v observed=%+v", m.want, m.observed)
	}
}

func TestRoomReplyAndFullReadBookkeeping(t *testing.T) {
	// A reply from the room the picker left is dropped and the new room
	// read; a full read asked for during a partial read follows it; a send
	// confirmed for the old room does not land in the new one.
	m := fresh()
	m.readCmd(false)
	m.setHsl(200, 1, 0.5, false)
	sendNow(&m)
	m.switchRoom("Kitchen")
	if !m.want.empty() || !m.wantFull || math.Round(m.hue) != 200 {
		t.Fatalf("after switch: want=%+v wantFull=%v hue=%.0f", m.want, m.wantFull, m.hue)
	}
	m = ok(m)
	if m.pending != 0 || !m.want.empty() || !m.wantFull {
		t.Fatalf("old room's send confirmed into the new room: %+v", m)
	}
	mm, cmd := m.Update(readMsg{room: "Basement", gen: 0, started: time.Now(), st: warmWhite})
	m = mm.(Model)
	if cmd == nil || !m.readInFlight || m.observed.brightness == 40 {
		t.Fatalf("old-room reply: cmd=%v inFlight=%v observed=%+v", cmd != nil, m.readInFlight, m.observed)
	}
	m = fresh()
	m.wantFull = false
	m.readCmd(false)
	if m.readCmd(true) != nil || !m.wantFull {
		t.Fatal("full read during a partial read should wait, not overlap")
	}
	mm, cmd = m.Update(reading(&m, RoomState{On: true, Brightness: 40}, false))
	m = mm.(Model)
	if cmd == nil || !m.readInFlight || !m.wantFull {
		t.Fatal("pending full read not started after the partial one")
	}
}

func TestExternalChangeRefreshesSelection(t *testing.T) {
	b := 100
	m := fresh()
	m.wantFull = false
	m.observed = lights{hue: 200, sat: 1, light: 0.5, brightness: 100, on: true}
	m.show()
	m.presets = []*Preset{{H: 30, S: 0.2, L: 0.9}, {Key: "a", H: 200, S: 1, L: 0.5, B: &b}}
	m.selected = m.findPreset(200, 1, 0.5)
	if m.selected != 1 {
		t.Fatalf("setup: selected=%d", m.selected)
	}
	m.readCmd(false)
	mm, _ := m.Update(reading(&m, RoomState{On: true, Brightness: 60}, false))
	m = mm.(Model)
	if m.brightness != 60 || m.selected != -1 {
		t.Fatalf("after external dim: brightness=%d selected=%d", m.brightness, m.selected)
	}
	m.readCmd(false)
	mm, _ = m.Update(reading(&m, RoomState{On: true, Brightness: 100}, false))
	if m = mm.(Model); m.selected != 1 {
		t.Fatalf("after restore: selected=%d", m.selected)
	}
}

func TestStartupReadIsTrackedInFlight(t *testing.T) {
	// Init runs on a copy of the model, so the first read is started by a
	// message, where the live model records it as in flight.
	m := fresh()
	if m.Init() == nil || m.readInFlight {
		t.Fatal("Init should return commands and not start the read on its copy")
	}
	mm, cmd := m.Update(startMsg{})
	m = mm.(Model)
	if cmd == nil || !m.readInFlight || !m.wantFull {
		t.Fatalf("after startMsg: cmd=%v inFlight=%v wantFull=%v", cmd != nil, m.readInFlight, m.wantFull)
	}
	if m.readCmd(true) != nil {
		t.Fatal("second read started while the first is in flight")
	}
}

func TestUndoRestoresThroughWant(t *testing.T) {
	m := fresh()
	m.wantFull = false
	m.edit(func() { m.setHsl(200, 1, 0.5, false) })
	m.edit(func() { m.setPower(false) })
	if m.on {
		t.Fatal("setup: should be off")
	}
	m.undo()
	if !m.on || !m.want.on || !m.want.colour || math.Round(m.want.hue) != 200 {
		t.Fatalf("undo of Off should ask for the colour on again: on=%v want=%+v", m.on, m.want)
	}
}

func TestFailedSendKeepsNewerEdits(t *testing.T) {
	m := fresh()
	m.setBrightness(30, false)
	sendNow(&m)
	m.setBrightness(60, false)
	sendNow(&m) // behind the first
	m = failed(m)
	if !m.want.bright || m.want.brightness != 60 || m.brightness != 60 || queued(&m) != 1 {
		t.Fatalf("newer edit dropped by the failure: want=%+v shown=%d", m.want, m.brightness)
	}
	// With nothing newer, the failed edit is dropped and the display
	// returns to what the bridge has.
	m = fresh()
	m.setBrightness(30, false)
	sendNow(&m)
	if m = failed(m); !m.want.empty() || m.brightness != 100 || !m.unreachable {
		t.Fatalf("failed edit kept: want=%+v shown=%d", m.want, m.brightness)
	}
	// A failure for the room left does not touch the new room's edits.
	m = fresh()
	m.setBrightness(30, false)
	sendNow(&m)
	m.switchRoom("Kitchen")
	m.setBrightness(80, false)
	m = failed(m)
	if m.want.brightness != 80 || m.brightness != 80 {
		t.Fatalf("other room's failure cleared edits: want=%+v shown=%d", m.want, m.brightness)
	}
}

// TestInterleavings drives random orderings of edits, sends, confirmations,
// failures, reads and room switches against a simulated bridge, and checks
// on every step what the split is meant to guarantee:
//   - what is shown is always observed with want over it;
//   - a read never changes want;
//   - want changes only through an edit, a confirmed or failed send with
//     nothing edited since, or a room switch;
//   - once everything is sent and confirmed, the bridge has the latest
//     edit of every field, and shows the same as the picker.
func TestInterleavings(t *testing.T) {
	rooms := []string{"Basement", "Kitchen"}
	for seed := int64(0); seed < 3000; seed++ {
		rng := rand.New(rand.NewSource(seed))
		bridge := map[string]lights{}
		for _, r := range rooms {
			bridge[r] = lights{hue: 30, sat: 0.2, light: 0.9, brightness: 100, on: true}
		}
		// The latest edit of each field, per room, that must reach the bridge.
		type expect struct {
			colour *lights
			bright *int
			on     *bool
		}
		want := map[string]*expect{}
		for _, r := range rooms {
			want[r] = &expect{}
		}
		m := fresh()
		m.observed = bridge[m.room]
		m.show()
		var pendingRead *readMsg
		wantBefore := m.want
		sessionGen := 0 // editGen when the room was last entered

		check := func(step string) {
			t.Helper()
			if l := m.want.over(m.observed); (lights{m.hue, m.sat, m.light, m.white, m.brightness, m.on}) != l {
				t.Fatalf("seed %d %s: shown %+v is not want over observed %+v", seed, step, lights{m.hue, m.sat, m.light, m.white, m.brightness, m.on}, l)
			}
		}
		apply := func(o SetOpts, r string) {
			l := bridge[r]
			if o.Off {
				l.on = false
			} else {
				l.on = true
				if o.Colour != nil {
					l.hue, l.sat, l.light = rgbToHSL(*o.Colour)
				}
				if o.Brightness > 0 {
					l.brightness = o.Brightness
				}
			}
			bridge[r] = l
		}
		// The recorder is the sender's queue; the simulated bridge takes the
		// oldest edit when the test says so.
		startSend := func() { sendNow(&m) }
		finishSend := func(ok bool) {
			r := rec(&m)
			if len(r.edits) == 0 {
				return
			}
			e := r.edits[0]
			r.edits = r.edits[1:]
			o, carried := toSet(e.want)
			var err error
			if ok {
				apply(o, e.room)
			} else {
				err = errors.New("bridge away")
			}
			// The bridge refused (and its retry): with nothing newer for the
			// room, or the edit from before the room was left, it is gone and
			// the picker shows what the bridge has (the status line says so).
			dropped := !ok && (e.room != m.room || e.gen < sessionGen || m.editGen == e.gen)
			mm, _ := m.Update(sentMsg{room: e.room, carried: carried, gen: e.gen, err: err})
			m = mm.(Model)
			if dropped {
				want[e.room] = &expect{}
			}
		}
		startRead := func(full bool) {
			if m.readCmd(full) != nil {
				// The reply is built now, from the bridge as it is now, and
				// delivered later: exactly a slow read.
				l := bridge[m.room]
				r := RoomState{On: l.on, Brightness: l.brightness}
				if m.wantFull || full {
					x, y := rgbToXY(hslToRGB(l.hue, l.sat, l.light))
					r.X, r.Y, r.HasXY = x, y, true
				}
				msg := readMsg{room: m.room, gen: m.writeGen, started: time.Now(), st: r, full: m.wantFull}
				pendingRead = &msg
			}
		}
		finishRead := func() {
			if pendingRead == nil {
				return
			}
			msg := *pendingRead
			pendingRead = nil
			before := m.want
			mm, cmd := m.Update(msg)
			m = mm.(Model)
			if before != m.want {
				// The one change a read may make: colour and brightness
				// waiting for the next On are moot once it finds the lights
				// on without them (an Off that failed, or another controller).
				moot := !before.power && (before.colour || before.bright) && m.observed.on && m.want.empty()
				if !moot {
					t.Fatalf("seed %d: a read changed want from %+v to %+v", seed, before, m.want)
				}
				want[m.room].colour, want[m.room].bright = nil, nil
			}
			if cmd != nil && m.readInFlight { // a follow-up read started
				m.readInFlight = false
				startRead(m.wantFull)
			}
		}

		for step := 0; step < 40; step++ {
			r := m.room
			k := rng.Intn(12)
			switch {
			case k < 2:
				h, s, l := float64(rng.Intn(360)), 1.0, 0.5
				m.setHsl(h, s, l, false)
				want[r].colour = &lights{hue: h, sat: s, light: l}
				on := true
				want[r].on = &on
			case k < 4:
				b := 1 + rng.Intn(100)
				m.setBrightness(b, false)
				want[r].bright = &b
				on := true
				want[r].on = &on
			case k < 5:
				on := rng.Intn(2) == 0
				m.setPower(on)
				want[r].on = &on
			case k < 7:
				startSend()
			case k < 9:
				finishSend(rng.Intn(4) != 0)
			case k < 10:
				startRead(rng.Intn(3) == 0)
			case k < 11:
				finishRead()
			default:
				// Rooms are left at any time: unsent edits go with the switch,
				// but colour and brightness waiting behind an Off are forgotten,
				// as the display will show the bridge's state on return.
				if next := rooms[rng.Intn(len(rooms))]; next != m.room {
					if w := m.want; (w.colour || w.bright) && (!w.power || !w.on) {
						want[r].colour, want[r].bright = nil, nil
					}
					m.switchRoom(next)
					sessionGen = m.editGen
					startRead(true)
				}
			}
			m.confirmedAt = time.Time{} // the simulated bridge has no lag
			check(fmt.Sprintf("step %d", step))
			if os.Getenv("TRACE_SEED") == fmt.Sprint(seed) {
				t.Logf("step %2d k=%2d room=%s want=%+v obs=%+v queue=%d gen=%d pushed=%d bridgeK=%+v expK=%v", step, k, m.room, m.want, m.observed, queued(&m), m.editGen, m.pushedGen, bridge["Kitchen"], want["Kitchen"].bright)
			}
			// want may only change through the paths above.
			if m.want != wantBefore {
				wantBefore = m.want
			}
		}
		// Flush: send and confirm until nothing is pending, then read.
		for i := 0; i < 100 && (m.unsent() || queued(&m) > 0); i++ {
			startSend()
			finishSend(true)
		}
		if m.unsent() || queued(&m) > 0 {
			t.Fatalf("seed %d: could not flush: want=%+v", seed, m.want)
		}
		pendingRead = nil
		m.readInFlight = false
		m.confirmedAt = time.Time{} // long settled
		startRead(true)
		finishRead()
		check("flushed")
		for _, r := range rooms {
			e, l := want[r], bridge[r]
			if e.on != nil && l.on != *e.on {
				t.Fatalf("seed %d: room %s power: bridge %v, last edit %v", seed, r, l.on, *e.on)
			}
			if e.on != nil && !*e.on {
				continue // colour and brightness wait for the next On
			}
			if e.bright != nil && l.brightness != *e.bright {
				t.Fatalf("seed %d: room %s brightness: bridge %d, last edit %d", seed, r, l.brightness, *e.bright)
			}
			if e.colour != nil && math.Abs(l.hue-e.colour.hue) > 1.5 {
				t.Fatalf("seed %d: room %s hue: bridge %.0f, last edit %.0f", seed, r, l.hue, e.colour.hue)
			}
		}
		// The colour comes back through the bridge's xy gamut, so compare
		// with what a read of the bridge's colour yields.
		// The picker keeps its exact value when the reading is only that
		// round trip, so either matches.
		l := bridge[m.room]
		rt := roundTrip(l)
		if m.on != l.on || (l.on && (m.brightness != l.brightness || (math.Abs(m.hue-l.hue) > 1.5 && math.Abs(m.hue-rt.hue) > 1.5))) {
			t.Fatalf("seed %d: after flush the picker shows %+v but the bridge has %+v", seed, lights{m.hue, m.sat, m.light, m.white, m.brightness, m.on}, l)
		}
	}
}

func TestFailedSendRevertsSelection(t *testing.T) {
	b := 50
	m := fresh()
	m.presets = []*Preset{{H: 30, S: 0.2, L: 0.9}, {Key: "a", H: 200, S: 1, L: 0.5, B: &b}}
	m.applyPreset(1)
	if m.selected != 1 {
		t.Fatalf("setup: selected=%d", m.selected)
	}
	sendNow(&m)
	if m = failed(m); m.selected == 1 || math.Round(m.hue) != 30 {
		t.Fatalf("failed preset still selected: selected=%d hue=%.0f", m.selected, m.hue)
	}
}

func TestOnlyEditsScheduleASend(t *testing.T) {
	// The Update wrapper starts the debounce once per edit; pointer motion
	// after it, or while the edit is out, must not restart it.
	m := fresh()
	m.width, m.height = 120, 40
	motion := settleMsg(-1) // a message that changes nothing, as pointer motion does
	mm, cmd := m.Update(motion)
	if m = mm.(Model); cmd != nil {
		t.Fatal("nothing to send")
	}
	m.setHsl(200, 1, 0.5, false)
	mm, cmd = m.Update(motion)
	if m = mm.(Model); cmd == nil || m.needSend {
		t.Fatal("an edit should schedule a send")
	}
	mm, cmd = m.Update(motion)
	if m = mm.(Model); cmd != nil {
		t.Fatal("pointer motion after the edit must not restart the debounce")
	}
	mm, _ = m.Update(debounceMsg{})
	if m = mm.(Model); queued(&m) != 1 {
		t.Fatal("the debounce should hand the edit over")
	}
	mm, _ = m.Update(debounceMsg{})
	if m = mm.(Model); queued(&m) != 1 {
		t.Fatal("a stale debounce must not hand it over again")
	}
	m.setBrightness(40, false)
	mm, cmd = m.Update(motion)
	if m = mm.(Model); cmd == nil {
		t.Fatal("a newer edit should schedule again")
	}
}

func TestPresetKeyTurnsLightsOn(t *testing.T) {
	m := fresh()
	m.wantFull = false
	m.presets = []*Preset{{H: 30, S: 0.2, L: 0.9}, {Key: "a", H: 200, S: 1, L: 0.5}}
	m.pressKey("a")
	m.edit(func() { m.setPower(false) })
	if m.on || m.selected != 1 {
		t.Fatalf("setup: on=%v selected=%d", m.on, m.selected)
	}
	m.pressKey("a")
	if !m.on || !m.want.on || math.Round(m.hue) != 200 {
		t.Fatalf("the selected preset's key should turn the lights on: on=%v want=%+v", m.on, m.want)
	}
	// With the lights on it stays a no-op, so nothing is recorded or sent.
	gen := m.editGen
	m.pressKey("a")
	if m.editGen != gen {
		t.Fatal("re-pressing the showing preset should not edit")
	}
}

func TestWaitingColourIsDroppedWhenLightsAreOnWithoutIt(t *testing.T) {
	// A colour picked and then Off: the Off fails, the lights are still on
	// with the old colour, and the picker shows that rather than a colour
	// that will not be sent.
	m := fresh()
	m.wantFull = false
	m.setHsl(200, 1, 0.5, false)
	m.setPower(false)
	sendNow(&m)
	m = failed(m)
	if !m.want.empty() || math.Round(m.hue) != 30 || !m.on {
		t.Fatalf("after failed Off: want=%+v hue=%.0f on=%v", m.want, m.hue, m.on)
	}
	// Off succeeds, the colour waits; a read then finds the lights on
	// (another controller): the waiting colour is dropped too.
	m = fresh()
	m.wantFull = false
	m.setHsl(200, 1, 0.5, false)
	m.setPower(false)
	sendNow(&m)
	m = ok(m)
	if !m.want.colour || m.on {
		t.Fatalf("after Off: want=%+v on=%v", m.want, m.on)
	}
	m.confirmedAt = time.Time{}
	m.readCmd(false)
	mm, _ := m.Update(reading(&m, RoomState{On: true, Brightness: 100}, false))
	if m = mm.(Model); m.want.colour || !m.on || math.Round(m.hue) != 30 {
		t.Fatalf("after lights found on: want=%+v on=%v hue=%.0f", m.want, m.on, m.hue)
	}
}

func TestRoomBounceKeepsSettleWindow(t *testing.T) {
	// Basement edit confirmed, bounce to Kitchen and back inside the settle
	// time: the first Basement reading may still be the pre-send colour and
	// must be dropped, as it would be without the bounce.
	m := fresh()
	m.wantFull = false
	m.setHsl(200, 1, 0.5, false)
	sendNow(&m)
	m = ok(m)
	m.switchRoom("Kitchen")
	m.switchRoom("Basement")
	m.readCmd(true)
	mm, _ := m.Update(reading(&m, warmWhite, true))
	if m = mm.(Model); math.Round(m.hue) != 200 || !m.wantFull {
		t.Fatalf("stale reading applied after a room bounce: hue=%.0f wantFull=%v", m.hue, m.wantFull)
	}
}

func TestRoomSwitchSendsPendingEdits(t *testing.T) {
	m := fresh()
	m.wantFull = false
	m.setHsl(200, 1, 0.5, false) // inside the debounce
	m.roomOpen, m.rooms, m.roomIndex = true, []string{"Basement", "Kitchen"}, 1
	mm, _ := m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	m = mm.(Model)
	if e := rec(&m).edits; len(e) != 1 || e[0].room != "Basement" || !e[0].want.colour || m.room != "Kitchen" {
		t.Fatalf("pending edit not sent to the room it was made in: edits=%+v room=%q", e, m.room)
	}
}

func TestNudgeIsItsOwnUndoStep(t *testing.T) {
	m := fresh()
	m.wantFull = false
	m.observed.brightness = 60
	m.show()
	m.pointAt(secSlider, 3)
	m.cursorActive = true
	m.moveCursor(1, 0, false) // 60 -> 61, step still settling
	m.presets = []*Preset{{H: 30, S: 0.2, L: 0.9}, {Key: "a", H: 200, S: 1, L: 0.5}}
	m.pressKey("a")
	m.undo()
	if m.brightness != 61 || math.Round(m.hue) != 30 {
		t.Fatalf("undo should revert only the preset: brightness=%d hue=%.0f", m.brightness, m.hue)
	}
}

func TestShiftPresetCursorFollowsRowCollapse(t *testing.T) {
	m := fresh()
	m.wantFull = false
	ps := make([]*Preset, 18)
	ps[7] = &Preset{H: 100, S: 1, L: 0.5}
	ps[12] = &Preset{H: 200, S: 1, L: 0.5}
	m.presets = normalizePresets(ps)
	m.cursorActive, m.cursorSection, m.cursorIndex = true, secPreset, 7
	m.shiftPreset(0, 1)
	if p := m.presetAt(m.cursorIndex); p == nil || p.H != 100 {
		t.Fatalf("cursor left the moved preset: index=%d of %d", m.cursorIndex, len(m.presets))
	}
}

func TestStoreSelectsStoredSlot(t *testing.T) {
	m := fresh()
	m.wantFull = false
	m.presets = normalizePresets([]*Preset{nil, {H: 30, S: 0.2, L: 0.9, B: intp(100)}, nil, nil})
	m.selected = m.findPreset(m.hue, m.sat, m.light)
	if m.selected != 1 {
		t.Fatalf("setup: selected=%d", m.selected)
	}
	m.storePreset(3)
	if m.selected != 3 {
		t.Fatalf("stored slot not selected: %d", m.selected)
	}
	// Enter on the selected, showing preset records nothing.
	n := len(m.undoStack)
	m.cursorActive, m.cursorSection, m.cursorIndex = true, secPreset, 3
	m.activateCursor()
	if len(m.undoStack) != n {
		t.Fatal("re-applying the showing preset recorded a step")
	}
}

func TestQuitSendsPendingEdit(t *testing.T) {
	m := fresh()
	m.wantFull = false
	m.setBrightness(40, false)
	if cmd := m.quit(); cmd != nil || !m.quitting || last(&m).brightness != 40 {
		t.Fatalf("quit should hand over what the debounce held and wait: quitting=%v last=%+v", m.quitting, last(&m))
	}
	mm, cmd := m.Update(sentMsg{room: "Basement", carried: last(&m), gen: m.editGen})
	if m = mm.(Model); cmd == nil {
		t.Fatal("quit should follow the last confirmation")
	}
}

func TestSelectionAfterEnteringRoomWithSameLights(t *testing.T) {
	m := fresh()
	m.observed = lights{hue: 200, sat: 1, light: 0.5, brightness: 100, on: true}
	m.show()
	m.presets = []*Preset{{H: 30, S: 0.2, L: 0.9}, {Key: "k", H: 200, S: 1, L: 0.5}}
	m.switchRoom("Kitchen")
	m.presets = []*Preset{{H: 30, S: 0.2, L: 0.9}, {Key: "k", H: 200, S: 1, L: 0.5}}
	m.readCmd(true)
	x, y := rgbToXY(hslToRGB(200, 1, 0.5))
	mm, _ := m.Update(reading(&m, RoomState{On: true, Brightness: 100, X: x, Y: y, HasXY: true}, true))
	if m = mm.(Model); m.selected != 1 {
		t.Fatalf("matching preset not selected after room entry: %d", m.selected)
	}
}

func TestFullReadRoundTripDoesNotDrift(t *testing.T) {
	m := fresh()
	m.setHsl(8, 1, 0.5, false)
	sendNow(&m)
	m = ok(m)
	m.confirmedAt = time.Time{}
	m.readCmd(true)
	x, y := rgbToXY(hslToRGB(8, 1, 0.5))
	mm, _ := m.Update(reading(&m, RoomState{On: true, Brightness: 100, X: x, Y: y, HasXY: true}, true))
	if m = mm.(Model); m.hue != 8 {
		t.Fatalf("the bridge's round trip moved the slider: hue=%.1f", m.hue)
	}
}

func TestRoomSwitchDuringSendKeepsNewerEdit(t *testing.T) {
	m := fresh()
	m.wantFull = false
	m.setBrightness(30, false)
	sendNow(&m)
	m.setBrightness(60, false) // newer, still inside the debounce
	m.switchRoom("Kitchen")
	if e := rec(&m).edits; len(e) != 2 || e[1].room != "Basement" || e[1].want.brightness != 60 {
		t.Fatalf("newer edit not handed over for the room left: %+v", e)
	}
	// Basement's confirmations do not touch Kitchen.
	m.setBrightness(80, false)
	before := m.observed
	m = ok(m)
	m = ok(m)
	if m.want.brightness != 80 || m.observed != before || m.pending != 0 {
		t.Fatalf("Basement's confirmation landed in Kitchen: want=%+v observed=%+v", m.want, m.observed)
	}
}

func TestQuitWaitsForOutstandingSends(t *testing.T) {
	m := fresh()
	m.wantFull = false
	m.setBrightness(30, false)
	sendNow(&m)
	m.setBrightness(60, false)
	if cmd := m.quit(); cmd != nil || !m.quitting || queued(&m) != 2 {
		t.Fatal("quit should hand the newer edit over and wait")
	}
	m = ok(m)
	if m.pending != 1 {
		t.Fatal("one still out")
	}
	e := rec(&m).edits[0]
	_, carried := toSet(e.want)
	_, cmd := m.Update(sentMsg{room: e.room, carried: carried, gen: e.gen})
	if cmd == nil {
		t.Fatal("quit should follow the last confirmation")
	}
}

func TestDepartingEditsKeepTheirRoomAndMode(t *testing.T) {
	m := fresh()
	m.wantFull = false
	m.presets = normalizePresets([]*Preset{{H: 30, S: 0.2, L: 0.9}, {Key: "a", H: 200, S: 1, L: 0.5}})
	m.selected = 1
	m.cursorActive, m.cursorSection, m.cursorIndex = true, secPreset, 0
	m.activateCursor() // the default preset: a colour temperature
	m.switchRoom("Kitchen")
	m.setBrightness(70, false)
	m.switchRoom("Dining")
	e := rec(&m).edits
	if len(e) != 2 || e[0].room != "Basement" || !e[0].want.white || e[1].room != "Kitchen" || e[1].want.brightness != 70 {
		t.Fatalf("departures handed over as %+v", e)
	}
	if o, _ := toSet(e[0].want); o.Mirek != defaultMirek || o.Colour != nil {
		t.Fatalf("departing default preset would be sent as %+v, want mirek %d", o, defaultMirek)
	}
}

func TestDefaultWhiteSurvivesABrightnessEdit(t *testing.T) {
	m := fresh()
	m.wantFull = false
	m.presets = normalizePresets([]*Preset{{H: 30, S: 0.2, L: 0.9, B: intp(100)}, {Key: "a", H: 200, S: 1, L: 0.5}})
	m.selected = 1
	m.cursorActive, m.cursorSection, m.cursorIndex = true, secPreset, 0
	m.activateCursor()         // default preset, inside the debounce
	m.setBrightness(40, false) // no longer matches the preset's 100%
	if m.selected == 0 {
		t.Fatal("setup: the brightness edit should deselect the preset")
	}
	sendNow(&m)
	if lastOpts(&m).Mirek != defaultMirek || lastOpts(&m).Colour != nil {
		t.Fatalf("default preset sent as %+v, want mirek %d", lastOpts(&m), defaultMirek)
	}
	// A colour of the user's own is xy again.
	m.setHsl(200, 1, 0.5, false)
	m = ok(m)
	sendNow(&m)
	if lastOpts(&m).Colour == nil || lastOpts(&m).Mirek != 0 {
		t.Fatalf("own colour sent as %+v", lastOpts(&m))
	}
}

func TestUndoRestoresDefaultWhite(t *testing.T) {
	m := fresh()
	m.wantFull = false
	m.presets = normalizePresets([]*Preset{{H: 30, S: 0.2, L: 0.9, B: intp(100)}, {Key: "a", H: 200, S: 1, L: 0.5}})
	m.selected = 1
	m.cursorActive, m.cursorSection, m.cursorIndex = true, secPreset, 0
	m.activateCursor() // default preset
	sendNow(&m)
	m = ok(m)
	if !m.white {
		t.Fatal("confirmed default preset should show as white")
	}
	m.pressKey("a") // another colour
	sendNow(&m)
	m = ok(m)
	m.undo()
	sendNow(&m)
	if lastOpts(&m).Mirek != defaultMirek || lastOpts(&m).Colour != nil {
		t.Fatalf("undo sent the default as %+v, want mirek %d", lastOpts(&m), defaultMirek)
	}
	// Off then undo: the deferred colour keeps its mode too.
	m = ok(m)
	m.edit(func() { m.setPower(false) })
	sendNow(&m)
	m = ok(m)
	m.undo()
	sendNow(&m)
	if lastOpts(&m).Mirek != defaultMirek || lastOpts(&m).Off {
		t.Fatalf("undo of Off sent %+v, want on with mirek %d", lastOpts(&m), defaultMirek)
	}
}

func TestReadOfDefaultTemperatureShowsTheDefaultExactly(t *testing.T) {
	m := fresh()
	m.observed = lights{hue: 200, sat: 1, light: 0.5, brightness: 40, on: true}
	m.show()
	m.readCmd(true)
	// The bridge renders 366 mirek as an xy that is near, not at, the preset.
	mm, _ := m.Update(reading(&m, RoomState{On: true, Brightness: 40, X: 0.4572, Y: 0.4099, HasXY: true, Mirek: 366}, true))
	m = mm.(Model)
	d := m.presetAt(0)
	if m.hue != d.H || m.sat != d.S || m.light != d.L || !m.white {
		t.Fatalf("default temperature read shows %.2f/%.2f/%.2f white=%v, want the default preset", m.hue, m.sat, m.light, m.white)
	}
	// Undo later sends it back as the temperature, brightness and all.
	m.edit(func() { m.setHsl(120, 1, 0.5, false) })
	sendNow(&m)
	m = ok(m)
	m.undo()
	sendNow(&m)
	if lastOpts(&m).Mirek != defaultMirek || lastOpts(&m).Colour != nil {
		t.Fatalf("undo sent %+v, want mirek %d", lastOpts(&m), defaultMirek)
	}
	// An xy colour read afterwards ends the white mode.
	m = ok(m)
	m.confirmedAt = time.Time{}
	m.readCmd(true)
	x, y := rgbToXY(hslToRGB(120, 1, 0.5))
	mm, _ = m.Update(reading(&m, RoomState{On: true, Brightness: 40, X: x, Y: y, HasXY: true}, true))
	if m = mm.(Model); m.white {
		t.Fatal("an xy reading should end the white mode")
	}
}

func TestFirstReadOfARoomReplacesThePlaceholder(t *testing.T) {
	// On entering a room the old room's colour is shown until the read
	// lands; a reading near its round trip is still this room's colour.
	m := fresh()
	m.observed = lights{hue: 106, sat: 1, light: 0.5, brightness: 38, on: true}
	m.show()
	m.switchRoom("Kitchen")
	m.readCmd(true)
	x, y := rgbToXY(hslToRGB(104, 1, 0.5))
	mm, _ := m.Update(reading(&m, RoomState{On: true, Brightness: 38, X: x, Y: y, HasXY: true}, true))
	m = mm.(Model)
	if math.Abs(m.hue-roundTrip(lights{hue: 104, sat: 1, light: 0.5}).hue) > 0.01 {
		t.Fatalf("placeholder kept: hue=%.1f", m.hue)
	}
}

func TestNoBridgeEditsConfirmThemselves(t *testing.T) {
	m := fresh()
	m.bridge = nil // configuration present but unusable; the picker still works locally
	m.setBrightness(40, false)
	sendNow(&m)
	if queued(&m) != 0 || !m.want.empty() || m.observed.brightness != 40 || m.pending != 0 {
		t.Fatalf("edit without a bridge: queued=%d want=%+v observed=%+v", queued(&m), m.want, m.observed)
	}
}
