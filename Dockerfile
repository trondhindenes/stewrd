# stewrd container image: a static binary on distroless, running as a non-root user.
#
#   make image                       # builds stewrd:dev
#   docker run -p 8080:8080 -p 9090:9090 -e STEWRD_DATABASE_URL=... stewrd:dev
#
# Ports: 8080 (API, console, /healthz, /readyz), 9090 (Prometheus /metrics).
FROM golang:1.27-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
ARG VERSION=dev
RUN CGO_ENABLED=0 go build -trimpath -ldflags "-s -w -X main.version=${VERSION}" -o /stewrd ./cmd/stewrd \
 && mkdir /data

FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /stewrd /stewrd
# /data holds the local master key file (if no key service is configured) and the bootstrap token.
# Mount a volume there, or use a key service and STEWRD_BOOTSTRAP_TOKEN.
COPY --from=build --chown=65532:65532 /data /data
WORKDIR /data
ENV STEWRD_ADDR=:8080 \
    STEWRD_METRICS_ADDR=:9090 \
    STEWRD_DATA_DIR=/data \
    STEWRD_LOG_FORMAT=json
EXPOSE 8080 9090
USER nonroot:nonroot
ENTRYPOINT ["/stewrd"]
CMD ["serve"]
