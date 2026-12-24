ARG GO_VERSION=1.27

FROM --platform=$BUILDPLATFORM golang:${GO_VERSION}-alpine AS build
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

FROM gcr.io/distroless/static-debian13:nonroot
COPY --from=build /out/legado-tts /usr/local/bin/legado-tts
COPY --from=build --chown=65532:65532 /out/cache /cache
EXPOSE 8080
USER nonroot:nonroot
ENTRYPOINT ["/usr/local/bin/legado-tts"]
