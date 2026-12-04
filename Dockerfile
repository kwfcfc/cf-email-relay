# syntax=docker/dockerfile:1
#   docker build -t cf-email-relay --build-arg VERSION=$(git describe --always) .

FROM golang:1.27-alpine AS build
WORKDIR /src
COPY go.mod ./
COPY cmd ./cmd
COPY internal ./internal
ARG VERSION=dev
ENV CGO_ENABLED=0
RUN go build -trimpath -ldflags "-s -w -X main.version=${VERSION}" -o /out/cf-email-relay ./cmd/cf-email-relay \
 && mkdir -p /out/spool

FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /out/cf-email-relay /usr/local/bin/cf-email-relay
COPY --from=build --chown=nonroot:nonroot /out/spool /var/lib/cf-email-relay
ENV RELAY_SPOOL_DIR=/var/lib/cf-email-relay \
    RELAY_LOG_FORMAT=json
VOLUME ["/var/lib/cf-email-relay"]
USER nonroot:nonroot
HEALTHCHECK --interval=60s --timeout=10s --start-period=2m \
  CMD ["/usr/local/bin/cf-email-relay", "health"]
ENTRYPOINT ["/usr/local/bin/cf-email-relay"]
CMD ["run"]
