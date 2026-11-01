# example: extend runlet with a tool the base image lacks (git and curl already ship)
FROM ghcr.io/purple4pur/runlet:1.0.0
RUN apk add --no-cache jq
COPY config.yaml /etc/runlet/config.yaml
