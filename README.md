# huelight

Philips Hue rooms from the terminal. `huelight serve` is a daemon that owns
the lights: it holds the room's state, presets, preset keys and undo
history, saves them in `~/.local/state/scott.huelight/presets.json`, and
talks to the bridge with
[openhue-go](https://github.com/openhue/openhue-go) using the OpenHue CLI's
configuration. `huelight` is the terminal colour picker, a client of the
daemon over `$XDG_RUNTIME_DIR/huelight.sock`.

The package installs user units: enable the socket once and systemd starts
the daemon on the picker's first connection.

    systemctl --user enable --now huelight.socket

    make build      # ./huelight for this machine
    make test
    make install    # go install into $(go env GOBIN), ~/go/bin by default

Or, once the repository is on GitHub, without a checkout:

    go install github.com/scottwis/huelight@latest
    make package    # Arch packages for aarch64 and x86_64 in dist/
    make clean

Keys and mouse are described at the top of `main.go`. Esc quits.

## First run

With no OpenHue configuration the picker opens on a setup screen instead of
the picker: it finds the bridge on the network (or takes its address), waits
for the link button, and writes the key to the OpenHue CLI's configuration
file, the one the CLI, the knob scripts and the shell panel read. `huelight
-setup` brings the screen back to pair again.

## Versions

`MAJOR` and `MINOR` are set at the top of the Makefile. The Release workflow,
which runs on every push to `main`, builds, tests, packages and publishes a
GitHub release tagged `vMAJOR.MINOR.<run number>-<attempt>`, with both packages
attached; a re-run of the same run bumps the attempt. The Arch package carries
that version as is: `pkgver` is `MAJOR.MINOR.<run>` and `pkgrel` the attempt.
A local build is versioned `<latest tag>-<user>-<short sha>`, which the
package spells with underscores since `pkgver` may not contain hyphens. The
PR workflow builds and tests.
