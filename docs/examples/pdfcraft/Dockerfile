# pdfcraft-cli as a containerized MCP server for open-agent workers.
#
# Self-contained: it clones https://github.com/storytold/pdfcraft itself (the build
# context is irrelevant), pinned to a release tag:
#   docker build -t pdfcraft-cli:v0.23.1 -f <this file> .
# Override with --build-arg PDFCRAFT_REF=<tag-or-sha-or-main>. Default v0.23.1 (2026-12);
# the servers reject unknown argument keys with -32602 since the 2026-10 releases.
#
# Two things learned the hard way:
#   * CARGO_BUILD_JOBS=4 — the release build of the full PDF engine OOM-kills
#     BuildKit at the default parallelism on an 8 GB Docker Desktop VM
#     ("rpc error: Unavailable: EOF" with no compiler error).
#   * The runtime base MUST match the builder's Debian release: rust:1.95-slim is
#     trixie (glibc 2.41); a bookworm-slim runtime fails with "GLIBC_2.38 not found".
ARG PDFCRAFT_REF=v0.23.1

FROM rust:1.95-slim AS build
ARG PDFCRAFT_REF
RUN apt-get update && apt-get install -y --no-install-recommends git ca-certificates && rm -rf /var/lib/apt/lists/*
WORKDIR /src
RUN git clone --depth 1 --branch "${PDFCRAFT_REF}" https://github.com/storytold/pdfcraft .
ENV CARGO_BUILD_JOBS=4
RUN cargo build --release -p pdfcraft-cli

FROM debian:trixie-slim
COPY --from=build /src/target/release/pdfcraft-cli /usr/local/bin/pdfcraft-cli
# The MCP server is confined to /work; mount the project directory there.
WORKDIR /work
ENTRYPOINT ["pdfcraft-cli"]
