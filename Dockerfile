# Go cross-compiles to the target platform, so the builder never needs emulation
FROM --platform=$BUILDPLATFORM golang:1-alpine AS builder

WORKDIR /app

COPY go.mod go.sum ./
RUN go mod download

COPY cmd/ cmd/
COPY internal/ internal/

ARG VERSION=dev
ARG TARGETOS TARGETARCH
ENV CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH

RUN go build -ldflags "-X main.Version=$VERSION" -o bin/service ./cmd/service
RUN go build -ldflags "-X main.Version=$VERSION" -o bin/cli ./cmd/cli
RUN mkdir /data

FROM gcr.io/distroless/static-debian13:nonroot

ENV PATH="/usr/local/bin:${PATH}"

COPY --from=builder /app/bin/service /usr/local/bin/service
COPY --from=builder /app/bin/cli /usr/local/bin/cli
COPY --from=builder --chown=65532:65532 /data /data

# hooklet.db and hooklet.sock are created in the working directory
WORKDIR /data

ENTRYPOINT ["service"]
