FROM golang:1.27-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
# modernc.org/sqlite is pure Go, so the binary needs no C library.
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/switchboard-hub ./cmd/switchboard-hub

FROM alpine:3.22
RUN apk add --no-cache ca-certificates && adduser -D -u 10001 hub && mkdir /data && chown hub /data
COPY --from=build /out/switchboard-hub /usr/local/bin/switchboard-hub
USER hub
VOLUME /data
EXPOSE 8443
ENTRYPOINT ["switchboard-hub"]
CMD ["serve", "-config", "/etc/switchboard/hub.json"]
