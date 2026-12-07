GO          ?= go
BIN_DIR     := bin
LDFLAGS     := -s -w
GUI_TAGS    ?= novulkan
CGO_GUI     ?= 1

GUI_BIN     := $(BIN_DIR)/iomux-gui
WIN_GUI_BIN := $(BIN_DIR)/iomux-gui.exe

.PHONY: all build build-windows build-all vet test run clean help

all: build

build:
	@mkdir -p $(BIN_DIR)
	CGO_ENABLED=$(CGO_GUI) $(GO) build -trimpath $(if $(GUI_TAGS),-tags $(GUI_TAGS),) -ldflags="$(LDFLAGS)" -o $(GUI_BIN) ./cmd/iomux-gui

build-windows:
	@mkdir -p $(BIN_DIR)
	GOOS=windows GOARCH=amd64 CGO_ENABLED=0 $(GO) build -trimpath -ldflags="$(LDFLAGS) -H=windowsgui" -o $(WIN_GUI_BIN) ./cmd/iomux-gui

build-all: build build-windows

vet:
	$(GO) vet $(if $(GUI_TAGS),-tags $(GUI_TAGS),) ./...
	GOOS=windows GOARCH=amd64 CGO_ENABLED=0 $(GO) vet ./...

test:
	$(GO) test -race $(if $(GUI_TAGS),-tags $(GUI_TAGS),) ./...

run: build
	./$(GUI_BIN)

clean:
	rm -f $(GUI_BIN) $(WIN_GUI_BIN)

help:
	@echo "IOMux Makefile targets:"
	@echo "  make build          Build Linux GUI binary (bin/iomux-gui; override GUI_TAGS='' for Vulkan)"
	@echo "  make build-windows  Cross-compile Windows GUI binary (bin/iomux-gui.exe)"
	@echo "  make build-all      Build both Linux and Windows GUI binaries"
	@echo "  make vet            Run go vet for Linux and Windows targets"
	@echo "  make test           Run Go tests with race detector"
	@echo "  make run            Build and launch IOMux GUI"
	@echo "  make clean          Remove compiled binaries from bin/"
