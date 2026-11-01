# runlet

HTTP server runs predefined local commands. Returns JSON: output, exit code, elapsed ms.

- static binary ~8 MB, stdlib + yaml.v3 only
- commands locked in config — caller cannot inject
- optional bearer-token auth
- per-command timeout + 1 MiB output cap per stream
- concurrent runs capped (`--max-concurrent`, default 4)

## Installation

### Binary

```sh
make build            # static binary ./runlet
```

### Docker image

```sh
docker pull ghcr.io/purple4pur/runlet:latest
```

## Usage

### Config

YAML only:

```yaml
listen: ":8080"
commands:
  disk:
    cmd: df
    args: ["-h"]
    timeout: 5s
  backup:
    cmd: /opt/backup.sh
    dir: /opt
    timeout: 300s
```

| Field     | Meaning                                                  |
| --------- | -------------------------------------------------------- |
| `listen`  | bind address, default `:8080`                            |
| `cmd`     | executable (via PATH) or multi-line shell block          |
| `args`    | fixed args, optional (not allowed with multi-line `cmd`) |
| `dir`     | working directory, optional                              |
| `timeout` | per-command timeout, overrides `--timeout`               |

Multi-line `cmd` (`|` block) runs as shell script — GitHub Actions style:

```yaml
commands:
  deploy:
    cmd: |
      cd /opt/app
      ./deploy.sh --env prod
      systemctl restart app
    timeout: 300s
```

- runs as `bash -c`, `set -e` prepended — first failing command stops script
- bash must be found on PATH: the Docker image ships it, a bare binary host needs `bash` installed
- `set -o pipefail` NOT auto-enabled — a pipeline exits with its last command's status. Add it inside the block when an early failing stage must fail the script
- timeout kills whole process group — script children cannot outlive it
- single-line `cmd` stays direct exec, no shell — `|` block opts into shell mode

Token from `RUNLET_TOKEN` env var, not config file. Unset = auth disabled + warning log.

### Server

```sh
RUNLET_TOKEN=secret ./runlet --config config.yaml
```

Flags (`-x` and `--x` same):

| Flag        | Default       | Meaning                         |
| ----------- | ------------- | ------------------------------- |
| `--config`         | `config.yaml` | config file                       |
| `--timeout`        | `60s`         | default command timeout           |
| `--max-concurrent` | `4`           | max concurrent runs, `0` = no cap |
| `--port`           | from config   | listen port, overrides `listen`   |
| `--version`        | ------------- | print version and exit            |

### API

| Endpoint           | Auth | Description                      |
| ------------------ | ---- | -------------------------------- |
| `POST /run/{name}` | yes  | run command, returns result JSON |
| `GET /commands`    | yes  | list available command names     |
| `GET /health`      | no   | liveness probe                   |

Request: `curl -X POST -H "Authorization: Bearer $TOKEN" localhost:8080/run/disk`

Response:

```json
{
  "exit": 0,
  "stdout": "Filesystem ...",
  "stderr": "",
  "ms": 42,
  "killed": false,
  "at": "2026-08-16T10:49:00Z"
}
```

`killed: true` = timeout hit, process killed (exit `-1`). `truncated: true` = output hit the per-stream cap and was cut; the key is absent when the output fits. `error` appears only when the command failed to start (binary not found).

Every run takes a slot. When all slots are busy, the server answers `429` with `{"error":"too many concurrent runs"}`. Set `--max-concurrent 0` to remove the cap.

## Docker

Base image `alpine:3.24`, not scratch — commands need busybox tools and shell. Ships `bash`, `git`, and `curl` on top of busybox. Only static binaries? Switch final stage to `scratch`, shave ~4 MB.

### docker run and compose

```sh
make docker           # versioned image from git tag
docker run -d -p 8080:8080 \
  -e RUNLET_TOKEN=secret \
  -v /path/to/config.yaml:/etc/runlet/config.yaml:ro \
  runlet
```

```yaml
# docker-compose.yml
services:
  runlet:
    image: runlet
    ports: ["8080:8080"]
    user: "1000:1000"
    environment:
      - RUNLET_TOKEN=secret
    volumes:
      - /path/to/config.yaml:/etc/runlet/config.yaml:ro
```

### Non-root

Listener and commands run with container user. Non-root via `--user UID:GID`:

```sh
docker run -d -p 8080:8080 --user 1000:1000 \
  -e RUNLET_TOKEN=secret \
  -v /path/to/config.yaml:/etc/runlet/config.yaml:ro \
  runlet
```

- image needs no writable files — any UID/GID works
- mounted config must be readable by that user (`chmod 644` or `chown 1000:1000`)
- root-only commands (e.g. `apt`) fail — that is the point

### Extend the image

The image ships busybox, `bash`, `git`, and `curl`. Add other tools via your own Dockerfile on top:

```dockerfile
FROM ghcr.io/purple4pur/runlet:1.0.0
RUN apk add --no-cache jq
COPY config.yaml /etc/runlet/config.yaml
```

```sh
docker build -t my-runlet .
docker run -d -p 8080:8080 -e RUNLET_TOKEN=secret my-runlet
```

Runnable example: `examples/git-tools/` — mount a repository at `/work/repo` (`-v /path/to/repo:/work/repo`) for the `git-status` command.

- alpine = musl — host glibc binaries (apt-installed) will not run. Use `apk add` or static releases (e.g. kubectl, helm, ripgrep ship static)
- arch must match image (amd64/arm64)
- no package manager needed? Mount static binaries into an empty dir: `-v ~/tools:/usr/local/bin:ro`. Never mount over populated dirs (`/usr/bin`, `/bin`) — mounts replace, hiding image content

## Development

### Build and Test

```sh
make build         # static binary, version from git
make test          # full test suite
make vet
make docker        # versioned image (CONTAINER=podman for podman)
```

Everything in `main.go` (config load, auth middleware, handlers, exec runner) + `main_test.go`. One file on purpose.

- Go 1.22+ — method+wildcard mux (`POST /run/{name}`), `context.AfterFunc`
- Linux-only — timeout kill: `syscall.SysProcAttr{Setpgid}` + process-group SIGKILL. Not Windows-portable
- deps: stdlib + `yaml.v3` only
- multi-line blocks: `bash -c` + `set -e` — bash-isms (`[[`, arrays, `pipefail`) are allowed. Single-line `cmd` stays direct exec for backward compatibility

### Versioning

Version from git, automatic. Tag on `main` = source of truth:

```sh
git tag v0.1.0                    # on main
make build                        # binary, version from git describe
./runlet --version                # runlet v0.1.0
make docker                       # image runlet:0.1.0
```

Tag format `vX.Y.Z`. Binary keeps `v`, image tag drops it. `git describe --tags --always --dirty` drives both:

- clean tag: binary `v0.1.0`, image `0.1.0`
- commits past tag: binary `v0.1.0-2-g7f3a2c1`, image `0.1.0-2-g7f3a2c1` — exact provenance
- dirty tree: `-dirty` suffix both

Override: `make build VERSION=v0.2.0-rc1`. Manual: `go build -ldflags "-X main.version=<tag>" -o runlet .` (default `dev`). Startup log shows deployed version: `runlet v0.1.0 listening on :8080`.

Push a tag to publish. Workflow `.github/workflows/docker.yml` then builds the multi-arch image and opens a GitHub release with generated notes. Re-running the job skips the release when it already exists. Notes generated by GitHub, not the local `.releases/` file, because that file is gitignored.
