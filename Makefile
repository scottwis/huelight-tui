# Version: MAJOR and MINOR are set here; the rest comes from where the build
# runs. Bump them by editing these two lines.
MAJOR := 0
MINOR := 2

GO      ?= go
BIN     := huelight
DIST    := dist
ARCHES  := aarch64 x86_64
SRC     := $(wildcard *.go) go.mod go.sum $(wildcard systemd/*)

# In GitHub Actions the version is MAJOR.MINOR.<run number>-<attempt>, and
# the package carries it as is: pkgver MAJOR.MINOR.<run>, pkgrel <attempt>
# (a re-run is a rebuild of the same source, which is what pkgrel counts).
# Locally it is <latest tag>-<user>-<short sha>, falling back to
# MAJOR.MINOR.0 before the first tag; pkgver may not hold hyphens, so there
# they become underscores and pkgrel is 1. Pass VERSION=... to override.
ifeq ($(GITHUB_ACTIONS),true)
  VERSION ?= $(MAJOR).$(MINOR).$(GITHUB_RUN_NUMBER)-$(GITHUB_RUN_ATTEMPT)
  PKGVER  := $(MAJOR).$(MINOR).$(GITHUB_RUN_NUMBER)
  PKGREL  := $(GITHUB_RUN_ATTEMPT)
else
  LATEST_TAG := $(patsubst v%,%,$(shell git describe --tags --abbrev=0 2>/dev/null))
  ifeq ($(LATEST_TAG),)
    LATEST_TAG := $(MAJOR).$(MINOR).0
  endif
  VERSION ?= $(LATEST_TAG)-$(shell id -un)-$(shell git rev-parse --short HEAD 2>/dev/null || echo nogit)
  PKGVER  := $(subst -,_,$(VERSION))
  PKGREL  := 1
endif
TARBALL := $(DIST)/src/$(BIN)-$(PKGVER).tar.gz

.PHONY: all build test clean install version package $(addprefix package-,$(ARCHES))

all: build

# The host-architecture binary, built in the tree.
build: $(BIN)

$(BIN): $(SRC)
	CGO_ENABLED=0 $(GO) build -buildvcs=false -trimpath -ldflags "-s -w -X main.version=$(VERSION)" -o $@ .

test:
	$(GO) test ./...

# `go install` of this module, into $(go env GOBIN), by default ~/go/bin.
install:
	CGO_ENABLED=0 $(GO) install -buildvcs=false -trimpath -ldflags "-s -w -X main.version=$(VERSION)" .

version:
	@echo $(VERSION)

clean:
	rm -rf $(BIN) $(DIST)

# Arch packages for both architectures: dist/huelight-<pkgver>-<pkgrel>-<arch>.pkg.tar.xz.
# makepkg takes CARCH from the environment, and build() in the PKGBUILD turns
# it into GOARCH, so the x86_64 package cross-compiles on an aarch64 host and
# the other way round. PKGVER and PKGREL reach the PKGBUILD through the environment.
package: $(addprefix package-,$(ARCHES))

$(TARBALL): $(SRC)
	mkdir -p $(dir $@)
	tar --transform 's,^,$(BIN)-$(PKGVER)/,' --sort=name --owner=0 --group=0 --mtime=@0 -czf $@ $(SRC)

$(addprefix package-,$(ARCHES)): package-%: $(TARBALL) PKGBUILD
	mkdir -p $(DIST)/build/$*
	cp PKGBUILD $(TARBALL) $(DIST)/build/$*/
	cd $(DIST)/build/$* && PKGVER=$(PKGVER) PKGREL=$(PKGREL) CARCH=$* PKGDEST=$(abspath $(DIST)) makepkg -f --noconfirm --cleanbuild
