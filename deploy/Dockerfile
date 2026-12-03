# The public demo, as at demo.gowebthings.com. Build from the repository's
# root:
#
#   docker build --platform linux/amd64 -f deploy/Dockerfile -t go-webthings-demo:latest .
#
# The image runs in demo mode (WEBTHINGS_DEMO): visitors open the admin
# with read-only guest accounts. The state folder /data holds the database
# and the uploads; mount it as tmpfs, so a restart, every night, starts the
# demo afresh with its sample content.
#
# Go builds for the target platform on the builder's own, so a build on an
# arm64 Mac needs no emulation.
FROM --platform=$BUILDPLATFORM golang:1.27.4-alpine AS build

ARG TARGETOS
ARG TARGETARCH

WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -tags nodynamic -trimpath -ldflags "-s -w" -o /out/demo .

FROM alpine:3.22

RUN apk add --no-cache ca-certificates tzdata \
	&& adduser -D -H -u 10001 demo \
	&& mkdir /data \
	&& chown demo /data

WORKDIR /app
COPY --from=build /out/demo /app/demo
COPY templates /app/templates
COPY translations /app/translations

ENV WEBTHINGS_DEMO=true \
	WEBTHINGS_LISTEN=:8080 \
	WEBTHINGS_STATE_DIR=/data \
	WEBTHINGS_ADMIN_LANGUAGE=en

USER demo
EXPOSE 8080
STOPSIGNAL SIGTERM
ENTRYPOINT ["/app/demo"]
