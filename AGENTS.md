# Coding Agent — Work Rules

## Default Skills
- `/caveman` and `/ponytail` are enabled by default if installed. Use compressed, minimal output in all responses.
- Remember to use `/record-each-step on` — auto-commits after every change on the working branch (e.g. `agent-working`), not on `main`. Enabled by default if the skill is installed.

## Sandbox Awareness
- You may be running inside a sandbox/Docker container with minimal tooling. Self-provision your dev environment (npm, python, node, etc.) as needed.
- After installing anything, tell the user what was installed and why.
- If the app listens on a port (e.g. dev server), tell the user which port to expose/map so they can access it.
- Do not attempt `git push` in the sandbox — the `ssh` binary is missing (`cannot run ssh`). Finish the local sync on the working branch, then report that the user must push from the host.

## Version Bumps
- First read the `Versioning` section in `README.md`.
- Tag new version `vX.Y.Z` always on `main`, never on `agent-working`.
- Write compact release notes in `/caveman` style: what changed since the last tag.
- Release notes are local-only — never commit them. Write them into `.releases/` (gitignored).

## Review Changes
- "review changes" = run `/ponytail-review` on the `agent-working` diff vs `main` (`git diff main...agent-working`), then apply the findings.
