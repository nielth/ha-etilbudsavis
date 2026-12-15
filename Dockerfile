# syntax=docker/dockerfile:1
FROM golang:1.27-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
ARG VERSION=dev
# Pure Go (no CGO): static binary; timetzdata embeds time zones.
RUN CGO_ENABLED=0 go build -trimpath -tags timetzdata \
    -ldflags "-s -w -X main.version=${VERSION}" -o /out/kjokkenhjelp ./cmd/kjokkenhjelp
RUN mkdir -p /out/data

FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /out/kjokkenhjelp /usr/local/bin/kjokkenhjelp
# The volume must be writable by the nonroot user (uid 65532).
COPY --from=build --chown=65532:65532 /out/data /data
COPY examples/household.yaml /examples/household.yaml
ENV KJOKKENHJELP_DATABASE=/data/kjokkenhjelp.db \
    KJOKKENHJELP_CONFIG=/config/kjokkenhjelp.yaml \
    KJOKKENHJELP_HTTP_ADDR=:8080
VOLUME ["/data"]
EXPOSE 8080
HEALTHCHECK --interval=60s --timeout=5s --start-period=20s CMD ["/usr/local/bin/kjokkenhjelp", "health"]
ENTRYPOINT ["/usr/local/bin/kjokkenhjelp"]
CMD ["serve"]
