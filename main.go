// huelight is a colour picker for Philips Hue rooms. It is two things in
// one binary: a daemon that owns the lights (`huelight serve`, started by
// systemd on the first connection to its socket), and the pickers that
// drive it: this terminal picker, `huelight ctl` for scripts and knobs, and
// the scott.huelight shell panel from its own package. The daemon keeps
// presets, keys, the room and the undo history in
// ~/.local/state/scott.huelight/presets.json, so every picker shows one
// state.
//
// On a machine with no OpenHue configuration the picker starts with a setup
// screen: it finds the bridge on the network (or takes its address), waits
// for the link button and writes the key to the OpenHue CLI's configuration
// file, so the CLI and the daemon are set up by the same step. -setup brings
// that screen back to pair again.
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

func init() {
	info, ok := debug.ReadBuildInfo()
	version = resolveVersion(version, info, ok)
}

const usage = `usage: huelight [-room <name>] [-setup]   the terminal picker
       huelight serve                      the daemon (systemd starts it)
       huelight ctl <command> [args]       one command to the daemon; prints the state
       huelight -version

ctl commands: get, hsl <h> <s> <l>, brightness <1-100>|+<n>|-<n>,
  nudge hue|sat|light|brightness <delta>, power on|off, toggle,
  preset|store|clear <slot>, move <from> <to>, key <slot> [<key>],
  undo, redo, room <name>, begin, end, reconnect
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
		case "ctl":
			os.Exit(ctl(os.Args[2:]))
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
		fmt.Println("huelight " + version)
		return
	}
	bg := terminalBackground()
	m := newModel(*room, bg, *setup)
	// The connection reports through the program, which exists only after
	// the model does: its goroutine waits for ready before the first Send.
	var p *tea.Program
	ready := make(chan struct{})
	m.link = dial(socketPath(), func(msg tea.Msg) { <-ready; p.Send(msg) })
	p = tea.NewProgram(m, tea.WithAltScreen(), tea.WithMouseAllMotion())
	close(ready)
	_, err := p.Run()
	os.Stdout.WriteString(pointerSeq("")) // give the terminal its pointer back
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

// ctl sends one command and prints the state as JSON.
func ctl(args []string) int {
	c, err := parseCommand(args)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		fmt.Fprint(os.Stderr, usage)
		return 2
	}
	st, err := control(socketPath(), c)
	if err != nil {
		fmt.Fprintln(os.Stderr, "huelight:", err)
		return 1
	}
	os.Stdout.Write(encode(st))
	return 0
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
