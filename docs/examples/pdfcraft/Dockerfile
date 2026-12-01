# pdfcraft-cli as a containerized MCP server for open-agent workers.
#
# Build (from a clone of https://github.com/storytold/pdfcraft):
#   docker build -t pdfcraft-cli:local -f <this file> .
#
# Two things learned the hard way:
#   * CARGO_BUILD_JOBS=4 — the release build of the full PDF engine OOM-kills
#     BuildKit at the default parallelism on an 8 GB Docker Desktop VM
#     ("rpc error: Unavailable: EOF" with no compiler error).
#   * The runtime base MUST match the builder's Debian release: rust:1.95-slim is
#     trixie (glibc 2.41); a bookworm-slim runtime fails with "GLIBC_2.38 not found".
FROM rust:1.95-slim AS build
WORKDIR /src
COPY . .
ENV CARGO_BUILD_JOBS=4
RUN cargo build --release -p pdfcraft-cli

FROM debian:trixie-slim
COPY --from=build /src/target/release/pdfcraft-cli /usr/local/bin/pdfcraft-cli
# The MCP server is confined to /work; mount the project directory there.
WORKDIR /work
ENTRYPOINT ["pdfcraft-cli"]
