# Build the server as a static binary and ship it on distroless. The builder
# and release archives both pin 1.26.11, the latest patch of the go.mod 1.26
# minor. The classic builder (no BuildKit-only syntax) is intentional: GitHub
# Actions and local Docker use the same instructions.
FROM golang:1.26.11@sha256:dd1390438221f8eeb6ac8d2c298a22a55a7212a09d2e66bee100f6103e036d62 AS build

WORKDIR /src

COPY go.mod go.sum ./
RUN go mod download

COPY . .

ARG VERSION=dev
ARG COMMIT=unknown
ARG CREATED=unknown

RUN CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build \
	-trimpath -buildvcs=false \
	-ldflags "-s -w \
		-X simpleagent/internal/version.Version=${VERSION} \
		-X simpleagent/internal/version.Commit=${COMMIT} \
		-X simpleagent/internal/version.Date=${CREATED}" \
	-o /out/server ./cmd/server

FROM gcr.io/distroless/static-debian12:nonroot@sha256:afa5c872c891853ca7fcf1f12c3edb23f7eeef36189728842dd51042ff57f7ab

ARG VERSION=dev
ARG COMMIT=unknown
ARG CREATED=unknown
ARG SOURCE_URL=https://github.com/jacob-bits/SimpleAgent

LABEL org.opencontainers.image.title="simpleagent" \
	org.opencontainers.image.description="SimpleAgent HTTP service" \
	org.opencontainers.image.source="${SOURCE_URL}" \
	org.opencontainers.image.version="${VERSION}" \
	org.opencontainers.image.revision="${COMMIT}" \
	org.opencontainers.image.created="${CREATED}" \
	org.opencontainers.image.licenses="MIT"

COPY --from=build /out/server /server

USER nonroot:nonroot
EXPOSE 8080

# The address is a container contract: the host maps a port to this listener.
# The config file and API keys still govern auth and storage.
ENTRYPOINT ["/server", "-addr", "0.0.0.0:8080"]
