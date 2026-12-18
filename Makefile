unexport BASH_ENV
GO ?= go
GARBLE ?= garble
GO_PKGS := ./cmd/... ./internal/...
TONED_PKG := ./cmd/toned
BIN_DIR := bin

VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo "dev")
RELEASE_SEED ?= $(shell printf '%s' "$(VERSION)" | shasum -a 256 | awk '{print substr($$1,1,22)}')
LDFLAGS_BASE := -s -w -X main.version=$(VERSION)
LDFLAGS_ONPREM := $(LDFLAGS_BASE) -X main.defaultEdition=onprem
LDFLAGS_CLOUD := $(LDFLAGS_BASE) -X main.defaultEdition=cloud
HARDEN_PKGS ?= tone/internal/auth,tone/internal/seed

.PHONY: all lint vet test build build-onprem build-cloud build-desktop build-hardened ui-desktop ui-web clean

all: lint vet test build

lint:
	./scripts/lint.sh

vet:
	$(GO) vet $(GO_PKGS)

test:
	$(GO) test -race -count=1 $(GO_PKGS)

build: build-onprem

build-onprem:
	@mkdir -p $(BIN_DIR)
	EDITION=onprem $(GO) build -trimpath -ldflags "$(LDFLAGS_ONPREM)" -o $(BIN_DIR)/ $(GO_PKGS)
	@cp -f $(BIN_DIR)/toned $(BIN_DIR)/toned-onprem

build-cloud:
	@mkdir -p $(BIN_DIR)
	EDITION=cloud $(GO) build -trimpath -ldflags "$(LDFLAGS_CLOUD)" -o $(BIN_DIR)/ $(GO_PKGS)
	@cp -f $(BIN_DIR)/toned $(BIN_DIR)/toned-cloud

ui-desktop:
	VITE_TARGET=desktop npm --prefix ui run build
	@mkdir -p cmd/toneapp/assets
	@find cmd/toneapp/assets -mindepth 1 ! -name '.gitkeep' ! -path 'cmd/toneapp/assets/tone-logo*' -delete
	@cp -R ui/dist/. cmd/toneapp/assets/
	@find cmd/toneapp/assets -type f -name '*.map' -delete

ui-web:
	VITE_TARGET=web npm --prefix ui run build
	@find ui/dist -type f -name '*.map' -delete

build-desktop: ui-desktop
	@mkdir -p $(BIN_DIR)
	$(GO) build -tags wails -trimpath -ldflags "$(LDFLAGS_BASE)" -o $(BIN_DIR)/toneapp ./cmd/toneapp

build-hardened:
	@mkdir -p $(BIN_DIR)
	GOGARBLE="$(HARDEN_PKGS)" EDITION=onprem $(GARBLE) -literals -seed="$(RELEASE_SEED)" build -trimpath -ldflags "$(LDFLAGS_ONPREM)" -o $(BIN_DIR)/toned-onprem-hardened $(TONED_PKG)
	GOGARBLE="$(HARDEN_PKGS)" EDITION=cloud $(GARBLE) -literals -seed="$(RELEASE_SEED)" build -trimpath -ldflags "$(LDFLAGS_CLOUD)" -o $(BIN_DIR)/toned-cloud-hardened $(TONED_PKG)

clean:
	rm -rf $(BIN_DIR) ui/dist cmd/toneapp/build deploy/.work
	@find cmd/toneapp/assets -mindepth 1 ! -name '.gitkeep' ! -path 'cmd/toneapp/assets/tone-logo*' -delete 2>/dev/null || true
