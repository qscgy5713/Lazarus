# Builds a static Lazarus binary, then packages it with the tools it shells
# out to at runtime: the docker CLI (to run sandbox containers — talking to
# the *host's* Docker daemon via the mounted socket, not a nested one),
# sqlite3 (for sqlite targets, which never touch Docker at all), gpg (for
# GPG-encrypted backups), and age (for age-encrypted backups). None of these
# are optional add-ons: leaving one out just means whichever target needs it
# fails with "executable file not found" instead of a clean feature gap.
FROM golang:1.25-alpine AS build
ARG VERSION=dev
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -ldflags "-s -w -X main.version=${VERSION}" -o /lazarus ./cmd/lazarus

FROM alpine:3.20
RUN apk add --no-cache docker-cli sqlite gnupg age ca-certificates tzdata \
    && addgroup -S -g 10001 lazarus \
    && adduser -S -u 10001 -G lazarus -h /var/lib/lazarus lazarus \
    && mkdir -p /var/lib/lazarus /etc/lazarus \
    && chown -R lazarus:lazarus /var/lib/lazarus
COPY --from=build /lazarus /usr/local/bin/lazarus
# Run as non-root by default; pass `--group-add <docker-gid>` if mounting /var/run/docker.sock.
USER lazarus
WORKDIR /var/lib/lazarus
ENTRYPOINT ["lazarus"]
CMD ["--config", "/etc/lazarus/lazarus.yml"]
