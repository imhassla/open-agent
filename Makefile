# open-agent — a single-binary multi-model agentic CLI.
# The default build is pure Go (permissive-licensed deps: go-diff, yaml.v3).
# The `treesitter` variant adds CGo tree-sitter for richer multi-language repo maps
# (requires a C toolchain).

# Install destination. Defaults to `go env GOBIN`, else $(go env GOPATH)/bin.
GOBIN ?= $(shell go env GOBIN)
ifeq ($(GOBIN),)
GOBIN := $(shell go env GOPATH)/bin
endif
BIN ?= $(GOBIN)/open-agent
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

.PHONY: build install dev dev-build test race preflight build-treesitter install-treesitter test-treesitter

build:
	$(GOBUILD) -o open-agent .

install:
	$(GOBUILD) -trimpath -ldflags "-s -w" -o $(BIN) .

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
# deepseek-v4.1-flash at low effort, the model the project runs on (live
# OpenRouter calls, a few cents). Other families are not benched before a
# release. Publish only on a green preflight.
preflight: install
	go test ./...
	$(BIN) bench --families lean --max-cost 0.08

# --- tree-sitter variant (CGo; needs clang/gcc) ---
build-treesitter:
	go build -tags treesitter -o open-agent .

install-treesitter:
	go build -tags treesitter -o $(BIN) .

test-treesitter:
	go test -tags treesitter ./...
