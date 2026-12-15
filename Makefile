unexport BASH_ENV
GO ?= go
GARBLE ?= garble
GO_PKGS := ./cmd/... ./internal/...
VOXD_PKG := ./cmd/voxd
BIN_DIR := bin

VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo "dev")
RELEASE_SEED ?= $(shell printf '%s' "$(VERSION)" | shasum -a 256 | awk '{print substr($$1,1,22)}')
LDFLAGS_BASE := -s -w -X main.version=$(VERSION)
LDFLAGS_ONPREM := $(LDFLAGS_BASE) -X main.defaultEdition=onprem
LDFLAGS_CLOUD := $(LDFLAGS_BASE) -X main.defaultEdition=cloud
HARDEN_PKGS ?= vox/internal/auth,vox/internal/seed,vox/internal/seal

.PHONY: all lint vet test build build-onprem build-cloud build-hardened clean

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
	@cp -f $(BIN_DIR)/voxd $(BIN_DIR)/voxd-onprem

build-cloud:
	@mkdir -p $(BIN_DIR)
	EDITION=cloud $(GO) build -trimpath -ldflags "$(LDFLAGS_CLOUD)" -o $(BIN_DIR)/ $(GO_PKGS)
	@cp -f $(BIN_DIR)/voxd $(BIN_DIR)/voxd-cloud

build-hardened:
	@mkdir -p $(BIN_DIR)
	GOGARBLE="$(HARDEN_PKGS)" EDITION=onprem $(GARBLE) -literals -seed="$(RELEASE_SEED)" build -trimpath -ldflags "$(LDFLAGS_ONPREM)" -o $(BIN_DIR)/voxd-onprem-hardened $(VOXD_PKG)
	GOGARBLE="$(HARDEN_PKGS)" EDITION=cloud $(GARBLE) -literals -seed="$(RELEASE_SEED)" build -trimpath -ldflags "$(LDFLAGS_CLOUD)" -o $(BIN_DIR)/voxd-cloud-hardened $(VOXD_PKG)

clean:
	rm -rf $(BIN_DIR) ui/dist cmd/voxapp/build deploy/.work
