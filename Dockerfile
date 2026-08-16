FROM golang:1.22-alpine AS build
WORKDIR /src
COPY go.mod main.go ./
RUN CGO_ENABLED=0 go build -ldflags="-s -w" -o /cmd-listener .

# alpine (not scratch): commands defined in config need real tools (busybox, shell)
FROM alpine:3.20
COPY --from=build /cmd-listener /usr/local/bin/cmd-listener
COPY config.json /etc/cmd-listener/config.json
EXPOSE 8080
ENTRYPOINT ["cmd-listener", "-config", "/etc/cmd-listener/config.json"]
