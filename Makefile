# open-agent — a single-binary multi-model agentic CLI.
# The default build is pure Go (permissive-licensed deps: go-diff, yaml.v3).
# The `treesitter` variant adds CGo tree-sitter for richer multi-language repo maps
# (requires a C toolchain).

# Install destination: $(PREFIX)/bin, in every user's PATH by default
# (/usr/local/bin). A per-user install: make install PREFIX=~/.local.
PREFIX ?= /usr/local
BINDIR ?= $(PREFIX)/bin
# Go's bin dir: only the dev binary goes there.
GOBIN ?= $(shell go env GOBIN 2>/dev/null)
ifeq ($(GOBIN),)
GOBIN := $(shell go env GOPATH 2>/dev/null)/bin
endif
# Dev binary: a DISTINCT name so it never shadows (or gets shadowed by) the
# Homebrew-installed `open-agent` at /opt/homebrew/bin. Invoke it as
# `open-agent-dev`; its `version` output is tagged `open-agent-dev` too.
DEVBIN ?= $(GOBIN)/open-agent-dev

# A machine with less than 2 GB of memory (a 512 MB Raspberry Pi) builds one
# package at a time under a tight heap: slower, but a clean build fits where a
# 512 MB board leaves room after its OS. In a container capped at 300 MB the
# old build was OOM-killed; this mode builds at 180 MB (arm64) and 250 MB
# (armv7, emulated). Override with LOWMEM=0 or LOWMEM=1.
# The smaller of the RAM and a container's cgroup limit (/proc/meminfo shows
# the host's RAM inside a container).
MEM_KB := $(shell m=$$(awk '/^MemTotal:/ {print $$2}' /proc/meminfo 2>/dev/null); \
	c=$$(cat /sys/fs/cgroup/memory.max 2>/dev/null); \
	if [ -n "$$c" ] && [ "$$c" != max ]; then c=$$((c / 1024)); if [ -z "$$m" ] || [ "$$c" -lt "$$m" ]; then m=$$c; fi; fi; \
	echo $$m)
LOWMEM ?= $(shell [ -n "$(MEM_KB)" ] && [ "$(MEM_KB)" -lt 2097152 ] && echo 1 || echo 0)
ifeq ($(LOWMEM),1)
GOBUILD := GOMEMLIMIT=80MiB GOGC=25 go build -p 1
else
GOBUILD := go build
endif

# go.mod needs Go 1.25; any Go from 1.21 fetches that toolchain itself under
# GOTOOLCHAIN=auto (a newer local Go is used as is). Debian-style installs and
# the official Docker images set it to local, which fails instead.
export GOTOOLCHAIN := auto

.PHONY: build install install-built dev dev-build test race preflight build-treesitter install-treesitter test-treesitter

build:
	$(GOBUILD) -o open-agent .

# install — build as yourself, then copy to $(BINDIR), with sudo only when
# that directory is not writable (no root-owned build files in the clone).
# Under `sudo make install` go is often off root's PATH: the binary already
# built is installed then. Warns when another open-agent comes first in PATH
# (an older ~/go/bin copy, a Homebrew one).
install:
	@if command -v go >/dev/null 2>&1; then \
		echo "$(GOBUILD) -trimpath -ldflags \"-s -w\" -o open-agent ."; \
		$(GOBUILD) -trimpath -ldflags "-s -w" -o open-agent . || exit 1; \
		if [ -n "$$SUDO_USER" ]; then chown "$$SUDO_USER" open-agent 2>/dev/null || true; fi; \
	elif [ -x open-agent ]; then \
		echo "go is not on this PATH; installing the open-agent built before"; \
	else \
		echo "go is not on this PATH (sudo drops it): run 'make install' as yourself — it asks for sudo only to copy"; exit 1; \
	fi
	@if mkdir -p "$(BINDIR)" 2>/dev/null && [ -w "$(BINDIR)" ]; then \
		install -m 755 open-agent "$(BINDIR)/open-agent"; \
	else \
		echo "$(BINDIR) is not writable; copying with sudo"; \
		sudo install -d "$(BINDIR)" && sudo install -m 755 open-agent "$(BINDIR)/open-agent" || exit 1; \
	fi
	@echo "installed $(BINDIR)/open-agent ($$("$(BINDIR)/open-agent" version 2>/dev/null))"
	@found=$$(command -v open-agent 2>/dev/null); \
	if [ -z "$$found" ]; then \
		echo "note: $(BINDIR) is not in your PATH — add it, or run $(BINDIR)/open-agent"; \
	elif [ "$$found" != "$(BINDIR)/open-agent" ]; then \
		echo "warning: 'open-agent' runs $$found, which comes first in PATH — remove it (or put $(BINDIR) first)"; \
	fi

# dev — build + install the dev binary as `open-agent-dev` (own name, own version
# label). Use this to test local changes WITHOUT touching the brew-managed
# `open-agent`. Run: `open-agent-dev <verb> ...`.
dev:
	go build -ldflags "-X main.devLabel=dev" -o $(DEVBIN) .
	@echo "installed $(DEVBIN)  —  run as: open-agent-dev version"

# dev-build — same dev binary, left in the working tree as ./open-agent-dev
# (not installed), for a throwaway local run.
dev-build:
	go build -ldflags "-X main.devLabel=dev" -o open-agent-dev .

test:
	go test ./...

race:
	go test -race ./...

# preflight — the pre-publication regression ritual: full test suite, then the
# execution-grounded bench on the default worker only — lean pins code to
# deepseek-v4.1-flash-1214 at low effort, the model the project runs on (live
# OpenRouter calls, a few cents). Other families are not benched before a
# release. Publish only on a green preflight.
preflight: build
	go test ./...
	./open-agent bench --families lean --max-cost 0.08

# --- tree-sitter variant (CGo; needs clang/gcc) ---
build-treesitter:
	go build -tags treesitter -o open-agent .

install-treesitter:
	go build -tags treesitter -o open-agent .
	@$(MAKE) --no-print-directory install-built

# install-built — copy an ./open-agent already built (install's copy step).
install-built:
	@if mkdir -p "$(BINDIR)" 2>/dev/null && [ -w "$(BINDIR)" ]; then \
		install -m 755 open-agent "$(BINDIR)/open-agent"; \
	else \
		sudo install -d "$(BINDIR)" && sudo install -m 755 open-agent "$(BINDIR)/open-agent"; \
	fi
	@echo "installed $(BINDIR)/open-agent"

test-treesitter:
	go test -tags treesitter ./...
