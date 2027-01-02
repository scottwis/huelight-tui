// huelight controls Philips Hue rooms. `huelight serve` is the daemon
// that owns them: it runs the state machine (statemachine.go) and talks
// to the bridge; systemd holds its Unix socket and starts it on the first
// connection. `huelight` is the terminal picker, a client of the daemon;
// the scott.huelight shell panel is another, and `huelight knob` a third,
// one click of a rotary knob per run (knob.go). Presets, keys, room and undo
// history live in ~/.local/state/scott.huelight/presets.json, which only
// the daemon writes.
//
// On a machine with no OpenHue configuration the picker starts with a setup
// screen while the daemon pairs: it finds the bridge on the network (or
// takes its address), waits for the link button and writes the key to the
// OpenHue CLI's configuration file, which is where it opens the bridge
// from. -setup brings that screen back to pair again.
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
	"flag"
	"fmt"
	"os"
	"runtime/debug"
	"strings"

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

const usage = `usage: huelight [-room <name>] [-setup]   the terminal picker
       huelight knob [-step <n>] up|down|toggle   one click of a knob; prints the level
       huelight serve                      the daemon (systemd starts it)
       huelight -version
`

func main() {
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "serve":
			if err := serve(); err != nil {
				fmt.Fprintln(os.Stderr, err)
				os.Exit(1)
			}
			return
		case "knob":
			if err := knob(os.Args[2:], socketPath(), os.Stdout); err != nil {
				fmt.Fprintln(os.Stderr, err)
				os.Exit(1)
			}
			return
		case "help", "-h", "--help":
			fmt.Print(usage)
			return
		}
	}
	room := flag.String("room", "", "Hue room to control (default: the room the picker last used)")
	setup := flag.Bool("setup", false, "pair with a bridge again, even if one is configured")
	showVersion := flag.Bool("version", false, "print the version and exit")
	flag.Usage = func() { fmt.Fprint(os.Stderr, usage) }
	flag.Parse()
	if *showVersion {
		info, ok := debug.ReadBuildInfo()
		fmt.Println("huelight " + resolveVersion(version, info, ok))
		return
	}
	bg := terminalBackground()
	// The connection reports through the program; it is opened from Update,
	// once the program runs.
	var p *tea.Program
	connect := func() link { return dial(socketPath(), func(msg tea.Msg) { p.Send(msg) }) }
	m := newModel(connect, *room, bg, *setup)
	p = tea.NewProgram(m, tea.WithAltScreen(), tea.WithMouseAllMotion())
	_, err := p.Run()
	os.Stdout.WriteString(pointerSeq("")) // give the terminal its pointer back
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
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
