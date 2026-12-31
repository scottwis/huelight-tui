# huelight

A terminal colour picker for Philips Hue rooms: the twin of the
`scott.huelight` Omarchy shell panel, sharing its presets, preset keys, room
and undo history through `~/.local/state/scott.huelight/presets.json`. It
talks to the bridge with [openhue-go](https://github.com/openhue/openhue-go)
using the OpenHue CLI's configuration, so run `openhue setup` once first.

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
