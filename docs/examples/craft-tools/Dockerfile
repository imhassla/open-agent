# One image, two MCP servers: pdfcraft-cli + vectorcraft-cli (storytold's pure-Rust
# PDF engine and vector-art tool). Self-contained — it clones both repos itself, so
# the build context is irrelevant:
#
#   docker build -t craft-tools:2026-12 -f Dockerfile .
#
# Pin the sources with --build-arg PDFCRAFT_REF=<tag-or-sha> VECTORCRAFT_REF=<…>
# to override the defaults, which are the 2026-12 release tags (pdfcraft v0.23.1,
# vectorcraft v0.25.1; both servers reject unknown argument keys with -32602).
#
# Lessons from the pdfcraft build, applied to both:
#   * CARGO_BUILD_JOBS=4 — a full release build OOM-kills BuildKit at default
#     parallelism on an 8 GB Docker Desktop VM ("rpc error: Unavailable: EOF").
#   * The runtime base MUST match the builder's Debian release (rust:1.95-slim is
#     trixie / glibc 2.41; bookworm fails with "GLIBC_2.38 not found").
#   * No ENTRYPOINT: each MCP server is its own `docker run … <binary> mcp …`.

ARG RUST_IMAGE=rust:1.95-slim
ARG PDFCRAFT_REF=v0.23.1
ARG VECTORCRAFT_REF=v0.25.1

FROM ${RUST_IMAGE} AS build-pdfcraft
ARG PDFCRAFT_REF
RUN apt-get update && apt-get install -y --no-install-recommends git ca-certificates && rm -rf /var/lib/apt/lists/*
WORKDIR /src
RUN git clone --depth 1 --branch "${PDFCRAFT_REF}" https://github.com/storytold/pdfcraft .
ENV CARGO_BUILD_JOBS=4
RUN cargo build --release -p pdfcraft-cli

FROM ${RUST_IMAGE} AS build-vectorcraft
ARG VECTORCRAFT_REF
RUN apt-get update && apt-get install -y --no-install-recommends git ca-certificates && rm -rf /var/lib/apt/lists/*
WORKDIR /src
RUN git clone --depth 1 --branch "${VECTORCRAFT_REF}" https://github.com/storytold/vectorcraft .
ENV CARGO_BUILD_JOBS=4
RUN cargo build --release -p vectorcraft-cli

FROM debian:trixie-slim
COPY --from=build-pdfcraft    /src/target/release/pdfcraft-cli    /usr/local/bin/pdfcraft-cli
COPY --from=build-vectorcraft /src/target/release/vectorcraft-cli /usr/local/bin/vectorcraft-cli
# Both servers confine themselves to the mounted project directory.
WORKDIR /work
CMD ["pdfcraft-cli", "--help"]
