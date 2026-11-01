# example: extend runlet with a tool the base image lacks (git and curl already ship)
FROM ghcr.io/purple4pur/runlet:1.0.0
RUN apk add --no-cache jq
# git-status runs here; mount a repository over this path at runtime
RUN mkdir -p /work/repo
COPY config.yaml /etc/runlet/config.yaml
