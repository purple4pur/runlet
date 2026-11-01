FROM golang:1.22-alpine AS build
# default to a CN-reachable proxy; override with --build-arg GOPROXY=...
ARG GOPROXY=https://goproxy.cn,direct
# image tag version, lands in the binary as main.version
ARG VERSION=dev
WORKDIR /src
COPY go.mod go.sum main.go ./
RUN CGO_ENABLED=0 GOPROXY=$GOPROXY go build -ldflags="-s -w -X main.version=$VERSION" -o /runlet .

# alpine (not scratch): commands defined in config need real tools (busybox, shell)
FROM alpine:3.20
# common tools most command sets touch; cached as one layer to keep rebuilds cheap
RUN apk add --no-cache bash git curl
COPY --from=build /runlet /usr/local/bin/runlet
COPY config.yaml /etc/runlet/config.yaml
EXPOSE 8080
ENTRYPOINT ["runlet", "--config", "/etc/runlet/config.yaml"]
