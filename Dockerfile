# Build stage — uses a pinned Go 1.26 image (no "latest").
FROM --platform=$BUILDPLATFORM golang:1.26-alpine AS builder

WORKDIR /src

COPY go.mod ./
RUN go mod download

COPY . .

ARG TARGETOS=linux
ARG TARGETARCH=amd64
RUN CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} \
    go build -trimpath -ldflags="-s -w" -o /out/gridops .

# Runtime stage — minimal Alpine with only the binary and config.
FROM alpine:3.20

RUN apk add --no-cache ca-certificates tzdata

COPY --from=builder /out/gridops /usr/local/bin/gridops
COPY config.json /etc/gridops/config.json

EXPOSE 53702

ENTRYPOINT ["gridops"]
CMD ["-config", "/etc/gridops/config.json"]
