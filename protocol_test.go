package main

import (
	"encoding/json"
	"testing"
)

func TestStateCarriesTheDefaultPreset(t *testing.T) {
	e := fresh()
	e.presets = normalizePresets([]*Preset{nil, {H: 200, S: 1, L: 0.5, Key: "a"}})
	e.defaultKey = "d"
	st := e.state()
	if len(st.Presets) != len(e.presets) || st.Presets[0] == nil || st.Presets[0].Key != "d" || st.Presets[0].H != defaultPreset.H {
		t.Fatalf("slot 0 should be the default preset with the default key: %+v", st.Presets[0])
	}
	if st.Presets[1].Key != "a" || st.Bridge != bridgeOK || st.Selected != -1 {
		t.Fatalf("state: %+v", st)
	}
	// The default preset in the state is a copy: a picker cannot change it.
	st.Presets[0].Key = "x"
	if e.defaultKey != "d" {
		t.Fatal("state shares the state machine's presets")
	}
	b, err := json.Marshal(st)
	if err != nil {
		t.Fatal(err)
	}
	var back State
	if err := json.Unmarshal(b, &back); err != nil || back.Room != "Basement" || back.Presets[0].Key != "x" {
		t.Fatalf("round trip: %v %+v", err, back)
	}
}

func TestCommandsReachTheStateMachine(t *testing.T) {
	e := fresh()
	e.bridge = nil
	e.statePath = t.TempDir() + "/p.json"
	e.presets = normalizePresets(nil)
	e.rooms = []string{"Basement", "Kitchen"}
	run := func(c Command) {
		t.Helper()
		if err := e.apply(c); err != nil {
			t.Fatalf("%+v: %v", c, err)
		}
		rec(e).fire(e)
	}
	run(Command{Cmd: cmdHsl, H: 120, S: 1, L: 0.5})
	run(Command{Cmd: cmdBrightness, Brightness: 40})
	if math0(e.hue) != 120 || e.brightness != 40 || !e.on {
		t.Fatalf("hsl/brightness: %+v", shown(e))
	}
	run(Command{Cmd: cmdBrightness, Brightness: 45})
	run(Command{Cmd: cmdBrightness, Brightness: 35})
	if e.brightness != 35 {
		t.Fatalf("brightness steps: %d", e.brightness)
	}
	run(Command{Cmd: cmdPower, On: false})
	if e.on {
		t.Fatal("power off")
	}
	run(Command{Cmd: cmdPower, On: true})
	if !e.on {
		t.Fatal("power on")
	}
	run(Command{Cmd: cmdPower, Toggle: true, On: true}) // toggle wins over on
	if e.on {
		t.Fatal("toggle off")
	}
	run(Command{Cmd: cmdPower, Toggle: true})
	if !e.on {
		t.Fatal("toggle on")
	}
	run(Command{Cmd: cmdStore, Slot: 2})
	run(Command{Cmd: cmdKey, Slot: 2, Key: "g"})
	run(Command{Cmd: cmdHsl, H: 10, S: 1, L: 0.5})
	run(Command{Cmd: cmdPress, Key: "g"})
	if e.selected() != 2 {
		t.Fatalf("pressing g should apply slot 2: selected %d", e.selected())
	}
	run(Command{Cmd: cmdPress, Key: "q"}) // no preset has it: nothing happens
	if e.selected() != 2 {
		t.Fatal("a key with no preset should do nothing")
	}
	if e.presets[2] == nil || e.presets[2].Key != "g" || *e.presets[2].B != 35 {
		t.Fatalf("store/key: %+v", e.presets[2])
	}
	run(Command{Cmd: cmdHsl, H: 0, S: 1, L: 0.5})
	run(Command{Cmd: cmdPreset, Slot: 2})
	if math0(e.hue) != 120 || e.selected() != 2 {
		t.Fatalf("preset: hue=%.0f selected=%d", e.hue, e.selected())
	}
	run(Command{Cmd: cmdMove, Slot: 2, To: 3})
	if e.presets[2] != nil || e.presets[3] == nil || e.presets[3].Key != "g" {
		t.Fatalf("move: %+v %+v", e.presets[2], e.presets[3])
	}
	run(Command{Cmd: cmdKey, Slot: 3})
	if e.presets[3].Key != "" {
		t.Fatal("key without a value should clear")
	}
	run(Command{Cmd: cmdUndo})
	if e.presets[3].Key != "g" {
		t.Fatal("undo")
	}
	run(Command{Cmd: cmdRedo})
	if e.presets[3].Key != "" {
		t.Fatal("redo")
	}
	run(Command{Cmd: cmdClear, Slot: 3})
	if e.presets[3] != nil {
		t.Fatal("clear")
	}
	run(Command{Cmd: cmdRoom, Room: "Kitchen"})
	if e.room != "Kitchen" {
		t.Fatal("room")
	}
	if err := e.apply(Command{Cmd: "nope"}); err == nil {
		t.Error("unknown command should be an error")
	}
}

func math0(v float64) float64 { return float64(int(v + 0.5)) }
