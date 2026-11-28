# syntax=docker/dockerfile:1
# Build on the native platform and cross-compile: no emulation needed for
# multi-arch images.
FROM --platform=$BUILDPLATFORM golang:1.26-alpine AS build
ARG TARGETOS TARGETARCH
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
ARG VERSION=dev
ENV CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH
RUN go build -trimpath -ldflags "-s -w -X main.version=${VERSION}" -o /out/signal-server ./cmd/server \
 && go build -trimpath -ldflags "-s -w -X main.version=${VERSION}" -o /out/signal-agent ./cmd/agent

FROM gcr.io/distroless/static-debian12:nonroot AS agent
COPY --from=build /out/signal-agent /usr/local/bin/signal-agent
USER nonroot:nonroot
ENTRYPOINT ["/usr/local/bin/signal-agent"]

FROM gcr.io/distroless/static-debian12:nonroot AS server
COPY --from=build /out/signal-server /usr/local/bin/signal-server
USER nonroot:nonroot
EXPOSE 8080
ENTRYPOINT ["/usr/local/bin/signal-server"]
