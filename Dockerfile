FROM golang:1.22-alpine AS build
WORKDIR /src
COPY go.mod go.sum main.go ./
RUN CGO_ENABLED=0 go build -ldflags="-s -w" -o /cmd-listener .

# alpine (not scratch): commands defined in config need real tools (busybox, shell)
FROM alpine:3.20
COPY --from=build /cmd-listener /usr/local/bin/cmd-listener
COPY config.yaml /etc/cmd-listener/config.yaml
EXPOSE 8080
ENTRYPOINT ["cmd-listener", "-config", "/etc/cmd-listener/config.yaml"]
