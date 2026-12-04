# syntax=docker/dockerfile:1
# Builds a single static binary; works for linux/amd64 and linux/arm64
# (Raspberry Pi, Orange Pi, Oracle/Google ARM or x86 VMs).
FROM --platform=$BUILDPLATFORM golang:1.26-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
ARG TARGETOS TARGETARCH VERSION=dev
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH \
    go build -trimpath -ldflags "-s -w -X main.version=${VERSION}" -o /out/heraldo ./cmd/heraldo
RUN mkdir -p /out/data

FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /out/heraldo /heraldo
COPY --from=build --chown=nonroot:nonroot /out/data /data
ENV DATA_DIR=/data LISTEN_ADDR=:8080
EXPOSE 8080
VOLUME /data
HEALTHCHECK --interval=1m --timeout=10s --start-period=30s CMD ["/heraldo", "healthcheck"]
ENTRYPOINT ["/heraldo"]
