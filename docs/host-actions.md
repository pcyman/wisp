# Host actions

Host actions let Pi or OpenCode invoke a specific host-owned Bash script without getting host credentials or a host shell. This version requires a native Linux Docker daemon that can bind-mount a Unix socket for the sandbox user. Docker Desktop is not supported for host actions.

Add definitions to the host config (`wisp config path`). Script paths are relative to that config file. Keep the config and `actions/` directory outside any mounted repository or profile.

## Quick test: `whoami`

Add this to the host config:

```toml
[actions.whoami]
script = "actions/whoami.sh"
inputs = { greeting = "string", name = "string" }
```

Save this as `actions/whoami.sh` next to the config file. It requires `jq` on the host.

```bash
#!/usr/bin/env bash
set -euo pipefail

payload=$(cat)
greeting=$(jq -er '.greeting' <<< "$payload")
name=$(jq -er '.name' <<< "$payload")
printf '%s, %s! Running as %s\n' "$greeting" "$name" "$(whoami)"
```

The script reads stdin once, then passes the saved JSON to both `jq` calls.
To test directly on the host, run this from the directory containing the config, using Bash:

```bash
bash actions/whoami.sh <<< '{"greeting":"Hello","name":"Wisp"}'
```

Then start Wisp with `wisp --allow-action whoami` and run this inside the sandbox:

```sh
/run/wisp/host-actions/wisp-action whoami '{"greeting":"Hello","name":"Wisp"}'
```

Both print `Hello, Wisp! Running as` followed by your host username. The helper wraps the output in a JSON response. The JSON input is a positional argument to `wisp-action`, but the script receives it on stdin, not as `$1`.

## More examples

```toml
[actions.app-health]
script = "actions/app-health.sh"
enabled_by_default = true

timeout_seconds = 10
max_output_bytes = 16384

[actions.create-pr]
script = "actions/create-pr.sh"
inputs = { title = "string", body = "string", draft = "boolean" }
```

For example, `actions/app-health.sh` could contain:

```bash
set -euo pipefail
exec /usr/bin/kubectl --context=dev --namespace=apps exec pod/api-0 \
  --container=api -- /app/bin/health-report
```

Use an absolute path for your host `kubectl` installation. Kubernetes RBAC does not restrict the command passed to `exec`; use a fixed command and target a workload the agent cannot modify.

- `wisp` exposes only actions marked `enabled_by_default = true`.
- `wisp --allow-action create-pr` also enables `create-pr` for that run. Repeat the flag for more actions.
- `wisp --no-default-actions --allow-action create-pr` enables only `create-pr`. With no `--allow-action`, it enables none.

**There is no approval prompt.** Any process in the sandbox can invoke enabled actions, repeatedly, as your host user. Reserve defaults for actions you would be comfortable running automatically. The broker serializes script execution and rejects concurrent calls while busy.

## From the sandbox

Tell the agent to use the command below. Wisp installs it only for runs with enabled actions. There is no agent-specific setup or image rebuild.

```sh
/run/wisp/host-actions/wisp-action --list
/run/wisp/host-actions/wisp-action app-health
/run/wisp/host-actions/wisp-action create-pr '{"title":"Add health reporting","body":"Adds a check.","draft":true}'
```

Use `ACTION -` to read the JSON object from stdin instead. The client prints a JSON response with `stdout`, `stderr`, `exit_code`, `timed_out`, and `truncated`. Its own exit status identifies request or transport failures, not the script's exit status. Scripts that could not start or did not finish normally can return `exit_code: -1`.

## Writing scripts

Wisp runs scripts with `/bin/bash` from the host `actions/` directory, not from the checkout. They receive validated JSON on stdin (or `{}` for an action without inputs). All declared keys are required; accepted types are `string`, `boolean`, `integer` (signed 64-bit), and `number`. Requests are capped at 32 KiB. The default timeout is 30 seconds, and the default output limit is 16 KiB per stream. A timeout stops the local process group; it does not undo remote operations.

For `create-pr`, parse the JSON with a host program such as `jq`. Pass title and body as quoted values (e.g. `--title="$title"`) and translate the boolean into a fixed `--draft` flag. Set the repository, head branch, and base branch in the script. Require the branch to be pushed separately. Never use `eval`, let inputs select a binary or supply arbitrary CLI arguments, or execute agent-writable scripts, Git hooks, or config.

Scripts use a fixed `PATH` with the host's `~/.local/bin` before the system directories, plus the host's `HOME` and optional `XDG_CONFIG_HOME`. They do not inherit the general host environment. Authenticate tools on the host first (for example with `gh auth login`); keep their credentials, config, helpers, and any other dependencies off sandbox mounts. Only print data that the agent may see. The broker does not redact script output.
