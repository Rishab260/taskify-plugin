GO ?= go
CGO_ENABLED ?= 1
BINARY ?= bin/taskify

INSTALL_DIR ?= $(shell $(GO) env GOBIN)
ifeq ($(strip $(INSTALL_DIR)),)
INSTALL_DIR := $(shell $(GO) env GOPATH)/bin
endif

.PHONY: build test install clean

build:
	@mkdir -p $(dir $(BINARY))
	CGO_ENABLED=$(CGO_ENABLED) $(GO) build -o $(BINARY) ./cmd/taskify

test:
	CGO_ENABLED=$(CGO_ENABLED) $(GO) test -race ./...

install: build
	@mkdir -p $(INSTALL_DIR)
	install -m 0755 $(BINARY) $(INSTALL_DIR)/taskify

clean:
	rm -rf bin
