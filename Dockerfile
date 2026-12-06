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
# VERSION and REVISION are set by the release workflow from the Git tag and
# commit; a local build says "dev".
ARG VERSION=dev
ARG REVISION=unknown
LABEL org.opencontainers.image.title="Holdfast" \
      org.opencontainers.image.description="Durable memory and state engine for AI agents, with an HTTP API and MCP" \
      org.opencontainers.image.source="https://github.com/ravistakumar/holdfast" \
      org.opencontainers.image.url="https://github.com/ravistakumar/holdfast" \
      org.opencontainers.image.documentation="https://github.com/ravistakumar/holdfast/blob/main/docs/running.md" \
      org.opencontainers.image.licenses="Apache-2.0" \
      org.opencontainers.image.version="${VERSION}" \
      org.opencontainers.image.revision="${REVISION}" \
      io.modelcontextprotocol.server.name="io.github.ravistakumar/holdfast"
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
