// huelight is a terminal colour picker for Philips Hue rooms: the twin of
// the scott.huelight shell panel, sharing its presets, keys, room and undo
// history through ~/.local/state/scott.huelight/presets.json.
//
// On a machine with no OpenHue configuration the picker starts with a setup
// screen: it finds the bridge on the network (or takes its address), waits
// for the link button and writes the key to the OpenHue CLI's configuration
// file, so the CLI, the knob scripts and the shell panel are set up by the
// same step. -setup brings that screen back to pair again.
//
// Keys: arrows walk the room, sliders, power buttons and preset slots
// (Shift+Left/Right nudges a slider by ten; Shift+arrows move a preset).
// Space or Enter picks a slot, saves the swatch into an empty one, presses a
// power button or opens the room list. Delete clears a slot. Dot then a
// character gives the slot a key; dot dot clears it; a key applies its
// preset. Ctrl+Z and Ctrl+Y undo and redo. Esc quits.
//
// Mouse: click or drag the colour field, hue strip and sliders; click a slot
// to pick it; drag the swatch to a slot to save it or a slot to a slot to
// move it; wheel over a slider to nudge it. Delete clears the slot under the
// cursor. The pointer becomes a hand over what can be dragged and a closed
// hand while dragging, in terminals that honour OSC 22 (foot, kitty, ghostty,
// xterm).
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"runtime/debug"
	"strings"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/muesli/termenv"
)

// version is set by the Makefile and PKGBUILD through -ldflags "-X main.version=...".
// A binary from `go install ...@vX.Y.Z-N` is built without that flag, so it
// falls back to the module version Go records in the binary.
var version = "dev"

func resolveVersion(ldflag string, info *debug.BuildInfo, ok bool) string {
	if ldflag != "" && ldflag != "dev" {
		return ldflag
	}
	if ok && info != nil && info.Main.Version != "" && info.Main.Version != "(devel)" {
		return strings.TrimPrefix(info.Main.Version, "v")
	}
	return ldflag
}

func main() {
	room := flag.String("room", "", "Hue room to control (default: the room the picker last used)")
	setup := flag.Bool("setup", false, "pair with a bridge again, even if one is configured")
	showVersion := flag.Bool("version", false, "print the version and exit")
	flag.Parse()
	if *showVersion {
		info, ok := debug.ReadBuildInfo()
		fmt.Println("huelight " + resolveVersion(version, info, ok))
		return
	}
	bg := terminalBackground()
	// The state machine's I/O comes back through the program, which exists
	// only after the model does: emit waits for ready before the first Send.
	var p *tea.Program
	ready := make(chan struct{})
	emit := func(msg tea.Msg) { <-ready; p.Send(msg) }
	h := &teaHost{emit: emit, snd: newSender((*Bridge).Set, func(msg any) { emit(msg) })}
	sm := newMachine(h, statePath(), *room, *setup)
	m := newModel(sm, bg)
	go h.snd.run()
	p = tea.NewProgram(m, tea.WithAltScreen(), tea.WithMouseAllMotion())
	close(ready)
	_, err := p.Run()
	os.Stdout.WriteString(pointerSeq("")) // give the terminal its pointer back
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

// teaHost runs the state machine's I/O and timers for the terminal picker:
// the sender takes the edits, reads run in goroutines, and everything
// comes back as a message to the program.
type teaHost struct {
	emit func(tea.Msg)
	snd  *sender
}

func (h *teaHost) push(e roomEdit) { h.snd.push(e) }

func (h *teaHost) read(b *Bridge, room string, full bool, gen int) {
	started := time.Now()
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), readTimeout)
		defer cancel()
		st, err := b.Read(ctx, room, full)
		h.emit(readMsg{room: room, gen: gen, started: started, st: st, err: err, full: full})
	}()
}

func (h *teaHost) rooms(b *Bridge) {
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), readTimeout)
		defer cancel()
		names, err := b.Rooms(ctx)
		h.emit(roomsMsg{names: names, err: err})
	}()
}

func (h *teaHost) after(d time.Duration, msg any) {
	time.AfterFunc(d, func() { h.emit(msg) })
}

// terminalBackground asks the terminal for its background, so the unfilled
// part of a colour well can be tinted against it.
func terminalBackground() RGB {
	out := termenv.DefaultOutput()
	if c := out.BackgroundColor(); c != nil {
		rgb := termenv.ConvertToRGB(c)
		if rgb.R > 0 || rgb.G > 0 || rgb.B > 0 || !out.HasDarkBackground() {
			return RGB{rgb.R, rgb.G, rgb.B}
		}
	}
	if out.HasDarkBackground() {
		return RGB{0.1, 0.1, 0.1}
	}
	return RGB{0.96, 0.96, 0.96}
}
