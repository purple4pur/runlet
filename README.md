# cmd-listener

Tiny HTTP server that runs **predefined** commands locally and returns the output, exit code, and elapsed time as JSON.

- Single static binary (~8 MB), stdlib + yaml.v3 only
- Commands are locked in a config file — HTTP callers can never inject args
- Optional bearer-token auth
- Per-command timeout + 1 MiB output cap per stream

## Run

```sh
go build -o cmd-listener .
CMD_LISTENER_TOKEN=secret ./cmd-listener --config config.yaml
```

Flags (both `-x` and `--x` forms work):

| Flag        | Default       | Meaning                          |
|-------------|---------------|----------------------------------|
| `--config`  | `config.yaml` | config file                      |
| `--timeout` | `60s`         | default command timeout          |
| `--port`    | from config   | listen port, overrides `listen`  |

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

| Field     | Meaning                                   |
|-----------|-------------------------------------------|
| `listen`  | bind address, default `:8080`             |
| `cmd`     | executable (resolved via PATH), or a multi-line shell block |
| `args`    | fixed args, optional (not allowed with multi-line `cmd`) |
| `dir`     | working directory, optional               |
| `timeout` | per-command timeout, overrides `--timeout` |

### Multi-line commands

A `cmd` containing a newline (`|` block) runs as a shell script — GitHub Actions style:

```yaml
commands:
  deploy:
    cmd: |
      cd /opt/app
      ./deploy.sh --env prod
      systemctl restart app
    timeout: 300s
```

- executed as `sh -c` with `set -e` prepended: the first failing command stops the script
- POSIX `sh` only — the image's busybox shell, no bash-isms (`[[`, arrays). `set -o pipefail` is **not** auto-enabled (dash aborts on it); add it inside the block yourself where supported
- a timeout kills the whole process group, so children of the script can't outlive it
- a single-line `cmd` stays a direct exec (no shell) — the `|` block is what opts into shell mode

Token comes from the `CMD_LISTENER_TOKEN` env var (not the config file). Unset = auth disabled + warning log.

## API

| Endpoint           | Auth | Description                          |
|--------------------|------|--------------------------------------|
| `POST /run/{name}` | yes  | run command, returns result JSON     |
| `GET /commands`    | yes  | list available command names         |
| `GET /health`      | no   | liveness probe                       |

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

`killed: true` means the timeout hit and the process was killed (exit `-1`). `error` is set when the command failed to start (e.g. binary not found).

## Docker

```sh
docker build -t cmd-listener .
docker run -d -p 8080:8080 \
  -e CMD_LISTENER_TOKEN=secret \
  -v /path/to/config.yaml:/etc/cmd-listener/config.yaml:ro \
  cmd-listener
```

Base image is `alpine:3.20` (not scratch) so commands can rely on busybox tools and a shell. If you only run static binaries, switch the final stage to `scratch` to shave ~4 MB.

## Non-root

The listener and every command it runs execute with the container's user. Run as non-root with `--user UID:GID`:

```sh
docker run -d -p 8080:8080 --user 1000:1000 \
  -e CMD_LISTENER_TOKEN=secret \
  -v /path/to/config.yaml:/etc/cmd-listener/config.yaml:ro \
  cmd-listener
```

```yaml
# docker-compose.yml
services:
  cmd-listener:
    image: cmd-listener
    ports: ["8080:8080"]
    user: "1000:1000"
    environment:
      - CMD_LISTENER_TOKEN=secret
    volumes:
      - /path/to/config.yaml:/etc/cmd-listener/config.yaml:ro
```

Notes:
- the image needs no writable files, so any UID/GID works out of the box
- a mounted config must be readable by that user (`chmod 644` or `chown 1000:1000`)
- commands needing root (e.g. `apt`) will fail with permission errors — that's the point

## Security notes

- single-line commands exec directly (`exec.Command(cmd, args...)`) — no shell
- multi-line blocks run under `sh`; the script comes only from the trusted config, and the HTTP request body is still ignored, so remote callers can't inject anything
- Commands are predefined in config; the request body is ignored
- Output is capped at 1 MiB per stream
- One worker process per request — no state shared between runs
