# runlet

HTTP server runs predefined local commands. Returns JSON: output, exit code, elapsed ms.

- static binary ~8 MB, stdlib + yaml.v3 only
- commands locked in config — caller cannot inject
- optional bearer-token auth
- per-command timeout + 1 MiB output cap

## Run

```sh
make build
RUNLET_TOKEN=secret ./runlet --config config.yaml
```

Flags (`-x` and `--x` same):

| Flag        | Default       | Meaning                         |
| ----------- | ------------- | ------------------------------- |
| `--config`  | `config.yaml` | config file                     |
| `--timeout` | `60s`         | default command timeout         |
| `--port`    | from config   | listen port, overrides `listen` |
| `--version` | -             | print version and exit          |

## Versioning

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

## Config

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

### Multi-line commands

`cmd` with newline (`|` block) runs as shell script — GitHub Actions style:

```yaml
commands:
  deploy:
    cmd: |
      cd /opt/app
      ./deploy.sh --env prod
      systemctl restart app
    timeout: 300s
```

- runs as `sh -c`, `set -e` prepended — first failing command stops script
- POSIX `sh` only (busybox in image). No bash-isms (`[[`, arrays)
- `set -o pipefail` NOT auto-enabled — dash aborts on it. Add inside block where supported
- timeout kills whole process group — script children cannot outlive it
- single-line `cmd` stays direct exec, no shell — `|` block opts into shell mode

Token from `RUNLET_TOKEN` env var, not config file. Unset = auth disabled + warning log.

## API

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
  "at": "2026-08-16T10:49:00Z",
  "error": ""
}
```

`killed: true` = timeout hit, process killed (exit `-1`). `error` set when command failed to start (binary not found).

## Docker

```sh
make docker        # versioned image from git tag
docker run -d -p 8080:8080 \
  -e RUNLET_TOKEN=secret \
  -v /path/to/config.yaml:/etc/runlet/config.yaml:ro \
  runlet
```

Plain `docker build -t runlet .` = `dev` version. Base image `alpine:3.20`, not scratch — commands need busybox tools and shell. Only static binaries? Switch final stage to `scratch`, shave ~4 MB.

## Extend with your own image

Image ships busybox basics only (no git, curl, etc.) — deliberate, keeps base light. Add tools via your own Dockerfile on top:

```dockerfile
FROM ghcr.io/purple4pur/runlet:1.0.0
RUN apk add --no-cache git curl jq
COPY config.yaml /etc/runlet/config.yaml
```

```sh
docker build -t my-runlet .
docker run -d -p 8080:8080 -e RUNLET_TOKEN=secret my-runlet
```

Runnable example: `examples/git-tools/`.

- alpine = musl — host glibc binaries (apt-installed) will not run. Use `apk add` or static releases (kubectl, helm, ripgrep ship static)
- arch must match image (amd64/arm64)
- no package manager needed? Mount static binaries into an empty dir: `-v ~/tools:/usr/local/bin:ro`. Never mount over populated dirs (`/usr/bin`, `/bin`) — mounts replace, hiding image content

## Non-root

Listener and commands run with container user. Non-root via `--user UID:GID`:

```sh
docker run -d -p 8080:8080 --user 1000:1000 \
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

- image needs no writable files — any UID/GID works
- mounted config must be readable by that user (`chmod 644` or `chown 1000:1000`)
- root-only commands (e.g. `apt`) fail — that is the point

## Security notes

- single-line commands exec directly (`exec.Command(cmd, args...)`) — no shell
- multi-line blocks run under `sh` — script only from trusted config, request body ignored. Remote callers cannot inject
- request body ignored — commands predefined in config
- output capped 1 MiB per stream
- one worker process per request — no shared state

## Develop

```sh
make build         # static binary, version from git
make test          # 16 tests
make vet
make docker        # versioned image
```

Everything in `main.go` (config load, auth middleware, handlers, exec runner) + `main_test.go`. One file on purpose.

- Go 1.22+ — method+wildcard mux (`POST /run/{name}`), `context.AfterFunc`
- Linux-only — timeout kill: `syscall.SysProcAttr{Setpgid}` + process-group SIGKILL. Not Windows-portable
- deps: stdlib + `yaml.v3` only
- multi-line blocks: POSIX `sh` + `set -e` — deliberate divergence from GitHub Actions (always shells `run:`); single-line stays direct exec for backward compatibility
