package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"os"
	"syscall"
	"time"
)

// huelight knob: a rotary knob's end of the wire. Each click is one run:
// connect, take the state the daemon answers with, send the one command
// that moves the room a step, wait for the state that answers it, and
// print the level shown, 0 for off, for whatever puts it on screen. The
// daemon does the rest: it turns an off room on for a brightness, settles a
// burst of steps into one request to the bridge, keeps reading the room for
// a while after the last click so the next finds it read, and keeps the
// undo history.

const knobUsage = "usage: huelight knob [-step <percent>] up|down|toggle"

func knob(args []string, path string, out io.Writer) error {
	fs := flag.NewFlagSet("knob", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	step := fs.Int("step", 5, "percent per click")
	if err := fs.Parse(args); err != nil || fs.NArg() != 1 {
		return errors.New(knobUsage)
	}
	dir := fs.Arg(0)
	if dir != "up" && dir != "down" && dir != "toggle" {
		return errors.New(knobUsage)
	}
	if *step < 1 || *step > 100 {
		return errors.New("huelight knob: -step is a percent, 1 to 100")
	}

	// Clicks overlap: a spun knob starts the next run before the last has
	// its answer, and two that read the same state would send the same
	// level, losing a step. One runs at a time, held from the state it
	// steps from to the answer that shows the step.
	lock, err := os.OpenFile(path+".knob.lock", os.O_CREATE|os.O_RDWR, 0o600) // beside the socket, so per user like it
	if err != nil {
		return fmt.Errorf("huelight knob: %w", err)
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
		return fmt.Errorf("huelight knob: %w", err)
	}

	c, err := net.DialTimeout("unix", path, 3*time.Second)
	if err != nil {
		return fmt.Errorf("the huelight daemon is not answering: %w", err)
	}
	defer c.Close()
	// The first state comes at once; a reading the daemon has out may take
	// it readTimeout; the answer to a command is immediate.
	c.SetDeadline(time.Now().Add(readTimeout + 2*time.Second))
	sc := bufio.NewScanner(c)
	sc.Buffer(make([]byte, 256*1024), 256*1024)
	next := func() (State, error) {
		for sc.Scan() {
			var st State
			if json.Unmarshal(sc.Bytes(), &st) == nil && st.Presets != nil {
				return st, nil
			}
		}
		if err := sc.Err(); err != nil {
			return State{}, fmt.Errorf("the huelight daemon did not answer: %w", err)
		}
		return State{}, errors.New("the huelight daemon closed the connection")
	}

	st, err := next()
	if err != nil {
		return err
	}
	if st.Bridge != bridgeOK {
		return fmt.Errorf("the bridge is not open: %s", st.Bridge)
	}
	// The first click after the room was left alone steps from what the
	// lights are at now, not what they were then: wait for the reading the
	// daemon started on this connection. Later clicks find it done.
	for !st.Read {
		if st, err = next(); err != nil {
			return err
		}
	}
	if st.Unreachable {
		return errors.New("the bridge is not answering")
	}
	cmd, ok := knobCommand(dir, *step, st)
	if ok {
		c.SetDeadline(time.Now().Add(5 * time.Second))
		cmd.ID = 1
		if _, err := c.Write(encode(cmd)); err != nil {
			return fmt.Errorf("the huelight daemon did not take the command: %w", err)
		}
		for st.Reply != cmd.ID {
			if st, err = next(); err != nil {
				return err
			}
		}
	}
	_, err = fmt.Fprintln(out, knobLevel(st))
	return err
}

// knobLevel is what a knob shows: the brightness, or 0 when the room is off.
func knobLevel(st State) int {
	if !st.On {
		return 0
	}
	return st.Brightness
}

// knobCommand is the command a click sends, from the state shown; false
// when there is nothing to send (turning down a room that is off).
func knobCommand(dir string, step int, st State) (Command, bool) {
	switch dir {
	case "toggle":
		return Command{Cmd: cmdPower, Toggle: true}, true
	case "up":
		// A brightness turns an off room on, so up from off lands at one step.
		return Command{Cmd: cmdBrightness, Brightness: min(knobLevel(st)+step, 100)}, true
	default:
		if !st.On {
			return Command{}, false
		}
		if lvl := st.Brightness - step; lvl >= 1 {
			return Command{Cmd: cmdBrightness, Brightness: lvl}, true
		}
		return Command{Cmd: cmdPower, On: false}, true // below the bottom is off
	}
}
