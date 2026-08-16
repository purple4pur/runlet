# runlet

HTTP server runs predefined local commands. Returns JSON: output, exit code, elapsed ms.

- static binary ~8 MB, stdlib + yaml.v3 only
- commands locked in config — caller cannot inject
- optional bearer-token auth
- per-command timeout + 1 MiB output cap

## Run

```sh
go build -o runlet .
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

Version injected at build time via ldflags; default `dev`. Git tag on `main` is single source of truth:

```sh
git tag v0.1.0                    # on main
go build -ldflags "-X main.version=v0.1.0" -o runlet .
./runlet --version                # runlet v0.1.0
docker build --build-arg VERSION=v0.1.0 -t runlet:v0.1.0 .
```

Same tag drives binary version and image tag. Startup log shows deployed version: `runlet v0.1.0 listening on :8080`.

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
docker build -t runlet .
docker run -d -p 8080:8080 \
  -e RUNLET_TOKEN=secret \
  -v /path/to/config.yaml:/etc/runlet/config.yaml:ro \
  runlet
```

Base image `alpine:3.20`, not scratch — commands need busybox tools and shell. Only static binaries? Switch final stage to `scratch`, shave ~4 MB.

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
go build -o runlet .   # static binary
go test ./...                # 16 tests: run, exit codes, auth, timeout, output cap, multi-line
go vet ./...
```

Everything in `main.go` (config load, auth middleware, handlers, exec runner) + `main_test.go`. No internal packages — one file on purpose.

- Go 1.22+ — method+wildcard mux (`POST /run/{name}`), `context.AfterFunc`
- Linux-targeted — timeout kill uses `syscall.SysProcAttr{Setpgid}` + process-group SIGKILL. Not Windows-portable
- zero-dep philosophy: stdlib + `yaml.v3` only, config parser is single external dep
- multi-line blocks: POSIX `sh` + `set -e` — deliberate divergence from GitHub Actions (always shells `run:`); single-line stays direct exec for backward compatibility
