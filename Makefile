unexport BASH_ENV
GO ?= go
GO_PKGS := ./cmd/... ./internal/...
BIN_DIR := bin

VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo "dev")
LDFLAGS_BASE := -s -w -X main.version=$(VERSION)
LDFLAGS_ONPREM := $(LDFLAGS_BASE) -X main.defaultEdition=onprem
LDFLAGS_CLOUD := $(LDFLAGS_BASE) -X main.defaultEdition=cloud

.PHONY: all lint vet test build build-onprem build-cloud clean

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

clean:
	rm -rf $(BIN_DIR)
