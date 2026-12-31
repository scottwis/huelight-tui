# Maintainer: Scott Wisniewski
# Built by `make package` in the source tree, once per architecture:
# the Makefile sets CARCH and build() picks GOARCH from it, so one host
# produces both the aarch64 and the x86_64 package. The Makefile also
# supplies the version (see VERSION there) through PKGVER and PKGREL in the
# environment.
pkgname=huelight
pkgver="${PKGVER:-0.0.0}"
pkgrel="${PKGREL:-1}"
pkgdesc="Philips Hue room controller: a daemon that owns the lights, a terminal picker and a ctl command"
arch=('x86_64' 'aarch64')
url="https://github.com/scottwis/huelight"
makedepends=('go')
optdepends=('openhue-cli: pairs the bridge and writes the configuration this reads')
# The binary is stripped by the Go linker (-s -w). The host's strip cannot
# read the other architecture's ELF, so makepkg must not try.
options=('!strip' '!debug')
source=("$pkgname-$pkgver.tar.gz")
sha256sums=('SKIP')

_goarch() {
  case "$CARCH" in
    x86_64) echo amd64 ;;
    aarch64) echo arm64 ;;
    *) echo "unsupported CARCH: $CARCH" >&2; return 1 ;;
  esac
}

build() {
  cd "$pkgname-$pkgver"
  export CGO_ENABLED=0 GOOS=linux GOARCH="$(_goarch)"
  export GOFLAGS="-trimpath -mod=readonly -modcacherw"
  # -buildvcs=false: the build dir may sit inside an unrelated git checkout.
  go build -buildvcs=false -ldflags "-s -w -X main.version=${PKGVER//_/-}-${pkgrel}" -o huelight .
}

check() {
  cd "$pkgname-$pkgver"
  # Tests can only run on the host's own architecture.
  [[ "$(_goarch)" == "$(go env GOHOSTARCH)" ]] || return 0
  export GOFLAGS="-mod=readonly -modcacherw"
  go test ./...
}

package() {
  cd "$pkgname-$pkgver"
  install -Dm755 huelight -t "$pkgdir/usr/bin"
  install -Dm644 systemd/huelight.socket systemd/huelight.service -t "$pkgdir/usr/lib/systemd/user"
}
