# huelight

A colour picker for Philips Hue rooms, in two parts in one binary:

- **The daemon** (`huelight serve`) owns the lights. It keeps the room, its
  presets and their keys, the undo history and the state file
  (`~/.local/state/scott.huelight/presets.json`), talks to the bridge with
  [openhue-go](https://github.com/openhue/openhue-go) using the OpenHue CLI's
  configuration, and publishes its state to every picker connected to its
  socket (`$XDG_RUNTIME_DIR/huelight.sock`). systemd starts it on the first
  connection and it leaves when alone for ten minutes, or when its binary on
  disk has been replaced, so an upgrade takes effect by itself.
- **The pickers** are views of it: the terminal picker (`huelight`), the
  `scott.huelight` Omarchy shell panel (its own package, `huelight-panel`),
  and `huelight ctl <command>` for scripts and knobs. They send commands and
  draw the state they are sent; none of them keeps state of its own beyond a
  cursor.

The wire is newline-delimited JSON: one `{"cmd": ...}` object per line in, one
state object per line out, to every connected picker whenever something
changed. `protocol.go` is the whole of it. `huelight ctl get` prints the state;
`huelight ctl brightness +5`, `huelight ctl preset 2`, `huelight ctl toggle`
and the rest are listed by `huelight help`.

    make build      # ./huelight for this machine
    make test
    make install    # go install into $(go env GOBIN), ~/go/bin by default
    make package    # Arch packages for aarch64 and x86_64 in dist/
    make clean

The package installs the binary and the user units `huelight.socket` and
`huelight.service`; `systemctl --user enable --now huelight.socket` once, and
the pickers find the daemon from then on (they also ask systemd to start the
socket if it is not).

Keys and mouse are described at the top of `main.go`. Esc quits.

## First run

With no OpenHue configuration the daemon runs unpaired, and the terminal
picker opens on a setup screen: it finds the bridge on the network (or takes
its address), waits for the link button, and writes the key to the OpenHue
CLI's configuration file, the one the CLI and the daemon read. The daemon
then picks the bridge up without a restart. `huelight -setup` brings the
screen back to pair again.

## Versions

`MAJOR` and `MINOR` are set at the top of the Makefile. The Release workflow,
which runs on every push to `main`, builds, tests, packages and publishes a
GitHub release tagged `vMAJOR.MINOR.<run number>-<attempt>`, with both packages
attached, and tells `scottwis/packages` to republish; a re-run of the same run
bumps the attempt. The Arch package carries that version as is: `pkgver` is
`MAJOR.MINOR.<run>` and `pkgrel` the attempt. A local build is versioned
`<latest tag>-<user>-<short sha>`, which the package spells with underscores
since `pkgver` may not contain hyphens. The PR workflow builds and tests.
