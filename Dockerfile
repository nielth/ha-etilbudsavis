# syntax=docker/dockerfile:1
FROM golang:1.27-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
ARG VERSION=dev
# Pure Go (no CGO): static binary; timetzdata embeds time zones.
RUN CGO_ENABLED=0 go build -trimpath -tags timetzdata \
    -ldflags "-s -w -X main.version=${VERSION}" -o /out/matpris ./cmd/matpris
RUN mkdir -p /out/data

FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /out/matpris /usr/local/bin/matpris
# The volume must be writable by the nonroot user (uid 65532).
COPY --from=build --chown=65532:65532 /out/data /data
COPY examples/household.yaml /examples/household.yaml
ENV MATPRIS_DATABASE=/data/matpris.db \
    MATPRIS_CONFIG=/config/matpris.yaml \
    MATPRIS_HTTP_ADDR=:8080
VOLUME ["/data"]
EXPOSE 8080
HEALTHCHECK --interval=60s --timeout=5s --start-period=20s CMD ["/usr/local/bin/matpris", "health"]
ENTRYPOINT ["/usr/local/bin/matpris"]
CMD ["serve"]
