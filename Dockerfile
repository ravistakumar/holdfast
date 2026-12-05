# syntax=docker/dockerfile:1

# ---- build -------------------------------------------------------------------
# Holdfast depends on nothing but the Go standard library, so the build needs
# no network access and produces one static binary.
FROM golang:1.27-alpine AS build
ARG VERSION=dev
WORKDIR /src
COPY . .
RUN CGO_ENABLED=0 go build -trimpath \
        -ldflags "-s -w -X main.version=${VERSION}" \
        -o /out/holdfast ./cmd/holdfast
# The runtime image has no shell, so the data directory is created here and
# copied across with the right owner.
RUN mkdir /out/data

# ---- runtime -----------------------------------------------------------------
# Distroless "static": CA certificates and time zones, no shell, no package
# manager. The process runs as an unprivileged user.
FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /out/holdfast /usr/local/bin/holdfast
COPY --from=build --chown=nonroot:nonroot /out/data /data

# Inside a container the server must listen on all interfaces to be reachable
# at all; who can reach it is decided by how the port is published (see
# docker-compose.yml, which publishes it to localhost only).
ENV HOLDFAST_ADDR=0.0.0.0:4653 \
    HOLDFAST_DATA_DIR=/data
EXPOSE 4653
VOLUME /data

HEALTHCHECK --interval=10s --timeout=3s --start-period=5s --retries=3 \
    CMD ["/usr/local/bin/holdfast", "healthcheck"]

ENTRYPOINT ["/usr/local/bin/holdfast"]
CMD ["serve"]
