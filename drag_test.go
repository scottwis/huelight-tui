package main

import (
	"testing"

	tea "github.com/charmbracelet/bubbletea"
)

func TestMouseDrag(t *testing.T) {
	p := newPicker(t)
	L := p.m.layout()
	sw := L.swatch
	slot := L.slots[2]
	ev := func(a tea.MouseAction, x, y int) {
		mm, _ := p.m.Update(tea.MouseMsg{X: x + padX, Y: y + padY, Action: a, Button: tea.MouseButtonLeft})
		p.m = mm.(Model)
		p.sync()
	}
	ev(tea.MouseActionPress, sw.x, sw.y)
	if p.m.drag != dragSwatch {
		t.Fatalf("press on swatch did not start drag: %v", p.m.drag)
	}
	ev(tea.MouseActionMotion, sw.x, sw.y+5)
	ev(tea.MouseActionMotion, slot.x+1, slot.y+1)
	if !p.m.dragMoved || p.m.hoverSlot != 2 {
		t.Fatalf("motion not tracked: moved=%v hover=%d", p.m.dragMoved, p.m.hoverSlot)
	}
	ev(tea.MouseActionRelease, slot.x+1, slot.y+1)
	if p.m.presetAt(2) == nil {
		t.Fatalf("release did not save preset: %+v", p.m.st.Presets)
	}
	// A slider drag is one undo step: begin on press, end on release.
	steps := len(p.e.undoStack)
	tr := L.tracks[3]
	ev(tea.MouseActionPress, tr.x+10, tr.y)
	ev(tea.MouseActionMotion, tr.x+20, tr.y)
	ev(tea.MouseActionMotion, tr.x+30, tr.y)
	if len(p.e.undoStack) != steps || !p.e.held {
		t.Fatalf("drag should hold one open step: steps=%d held=%v", len(p.e.undoStack), p.e.held)
	}
	ev(tea.MouseActionRelease, tr.x+30, tr.y)
	if len(p.e.undoStack) != steps+1 || p.e.held {
		t.Fatalf("release should close the step: steps=%d held=%v", len(p.e.undoStack), p.e.held)
	}
}
