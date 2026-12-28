GO          ?= go
BIN_DIR     := bin
VERSION     ?= $(shell git describe --tags --exact-match 2>/dev/null || echo dev)
LDFLAGS     := -s -w -X github.com/tech-house-blr/iomux/internal/version.Version=$(VERSION)
GUI_TAGS    ?= novulkan
CGO_GUI     ?= 1

GUI_BIN     := $(BIN_DIR)/iomux-gui
WIN_GUI_BIN := $(BIN_DIR)/iomux-gui.exe

.PHONY: all build build-windows build-all vet test fmt-check ci security run clean help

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

fmt-check:
	@UNFMT="$$(gofmt -l .)"; \
	if [ -n "$$UNFMT" ]; then \
		echo "Files need gofmt:"; \
		echo "$$UNFMT"; \
		exit 1; \
	fi

ci: fmt-check vet test build-all
	@echo "Local CI passed (fmt-check, vet, test, build-all)."

security:
	@command -v govulncheck >/dev/null 2>&1 || { echo "Install govulncheck: go install golang.org/x/vuln/cmd/govulncheck@latest"; exit 1; }
	govulncheck $(if $(GUI_TAGS),-tags $(GUI_TAGS),) ./...
	GOOS=windows GOARCH=amd64 CGO_ENABLED=0 govulncheck ./...
	@if command -v gosec >/dev/null 2>&1; then \
		gosec $(if $(GUI_TAGS),-tags $(GUI_TAGS),) -no-fail -fmt text ./...; \
	else \
		echo "Note: gosec not installed (optional): go install github.com/securego/gosec/v2/cmd/gosec@latest"; \
	fi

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
	@echo "  make ci             Run all local CI checks (gofmt, vet, test, build-all)"
	@echo "  make security       Run govulncheck (Linux + Windows) and gosec locally"
	@echo "  make run            Build and launch IOMux GUI"
	@echo "  make clean          Remove compiled binaries from bin/"
