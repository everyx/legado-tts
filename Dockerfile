ARG GO_VERSION=1.27
ARG RUST_VERSION=1.101.0

# Build the native mili-tts cdylib on the build platform and cross-compile for TARGETARCH.
FROM --platform=$BUILDPLATFORM rust:${RUST_VERSION}-bookworm AS mili-build
ARG TARGETARCH
WORKDIR /src
RUN set -eu; \
    host_arch="$(dpkg --print-architecture)"; \
    case "${TARGETARCH}" in \
      amd64) \
        if [ "$host_arch" != "amd64" ]; then echo "unsupported cross build: ${host_arch} -> amd64" >&2; exit 1; fi; \
        rustup target add x86_64-unknown-linux-gnu ;; \
      arm64) \
        if [ "$host_arch" != "arm64" ]; then \
          apt-get update && apt-get install -y --no-install-recommends gcc-aarch64-linux-gnu libc6-dev-arm64-cross && \
          rm -rf /var/lib/apt/lists/*; \
        fi; \
        rustup target add aarch64-unknown-linux-gnu ;; \
      *) echo "unsupported TARGETARCH=${TARGETARCH}" >&2; exit 1 ;; \
    esac
COPY mili-ffi/Cargo.toml mili-ffi/Cargo.lock mili-ffi/rust-toolchain.toml /src/mili-ffi/
COPY mili-ffi/src /src/mili-ffi/src
COPY mili-ffi/include /src/mili-ffi/include
RUN set -eu; \
    host_arch="$(dpkg --print-architecture)"; \
    case "${TARGETARCH}" in \
      amd64) \
        target=x86_64-unknown-linux-gnu ;; \
      arm64) \
        target=aarch64-unknown-linux-gnu; \
        if [ "$host_arch" != "arm64" ]; then \
          export CARGO_TARGET_AARCH64_UNKNOWN_LINUX_GNU_LINKER=aarch64-linux-gnu-gcc \
                 CC_aarch64_unknown_linux_gnu=aarch64-linux-gnu-gcc; \
        fi ;; \
      *) echo "unsupported TARGETARCH=${TARGETARCH}" >&2; exit 1 ;; \
    esac; \
    cargo build --locked --release --manifest-path mili-ffi/Cargo.toml --target "$target" && \
    mkdir -p /out && cp "mili-ffi/target/$target/release/libmili_ffi.so" /out/libmili_ffi.so

# Download and SHA-256 verify the pinned mili model files.
FROM --platform=$BUILDPLATFORM debian:bookworm-slim AS models
RUN apt-get update && apt-get install -y --no-install-recommends ca-certificates curl && rm -rf /var/lib/apt/lists/*
COPY scripts/fetch-mili-models.sh /tmp/fetch-mili-models.sh
RUN chmod +x /tmp/fetch-mili-models.sh && /tmp/fetch-mili-models.sh /mili-models

FROM --platform=$BUILDPLATFORM golang:${GO_VERSION}-bookworm AS build
ARG TARGETOS
ARG TARGETARCH
ARG VERSION=dev
WORKDIR /src

COPY go.mod go.sum ./
RUN go mod download

COPY . .
RUN CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} \
    go build -trimpath -ldflags="-s -w -X main.version=${VERSION}" -o /out/legado-tts . \
    && mkdir -p /out/cache

# Runtime needs glibc/libdl for purego dynamic loading, so it is glibc Debian rather than distroless/static.
FROM debian:bookworm-slim
RUN apt-get update && apt-get install -y --no-install-recommends ca-certificates libgcc-s1 && \
    rm -rf /var/lib/apt/lists/* && \
    groupadd -g 65532 nonroot && useradd -u 65532 -g 65532 -M -s /usr/sbin/nologin nonroot && \
    mkdir -p /app/models/mili /cache /usr/share/doc/legado-tts && chown 65532:65532 /cache
COPY --from=build /out/legado-tts /usr/local/bin/legado-tts
COPY --from=mili-build /out/libmili_ffi.so /usr/local/lib/libmili_ffi.so
RUN ldconfig
COPY --from=models /mili-models /app/models/mili
COPY mili-ffi/LICENSE /usr/share/doc/legado-tts/mili-tts-LICENSE
COPY mili-ffi/NOTICE /usr/share/doc/legado-tts/mili-tts-NOTICE
COPY mili-ffi/chibi-NOTICE /usr/share/doc/legado-tts/chibi-tts-NOTICE
WORKDIR /app
EXPOSE 8080
USER 65532:65532
ENTRYPOINT ["/usr/local/bin/legado-tts"]
