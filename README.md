# Wisp

Wisp runs [OpenCode](https://opencode.ai/) or the
[Pi agent harness](https://pi.dev/) in a small Docker sandbox for the current
project. The project is mounted read-write, while agent state is mounted only
where needed. AWS access is opt-in
and, when configured, is supplied through a separate credential broker that
assumes a configured role. Azure CLI (`az`) is included in the sandbox image;
Azure service-principal login is opt-in through explicit `WISP_AZURE_*`
environment variables; see [Azure authentication](docs/azure.md).

## Requirements

- Linux or macOS
- A local Docker daemon or Docker Desktop
- Docker 20.10+, Compose 2.24+, and Buildx 0.11+ for image builds
- AWS CLI when the optional AWS source-credential workflow requires it (for example, SSO login)
- Go 1.23+ when building from source

Remote Docker daemons and Windows are not supported.

## Install

Build from source and place the resulting binary on your `PATH`:

```sh
go build -trimpath -o ~/.local/bin/wisp ./cmd/wisp
```

## Get started

Create and validate the config:

```sh
wisp config init
${EDITOR:-vi} "$(wisp config path)"
wisp config validate
```

AWS and the EKS kubeconfig integration are enabled for a run only when an
alias is selected using `--aws ALIAS` or `aws.default`. Configure a role:

```toml
[aws]
default = "development"

[aws.aliases.development]
role_arn = "arn:aws:iam::123456789012:role/Wisp"
# profile = "company-development" # optional
region = "eu-west-1"
# eks_cluster = "development-cluster"
```

`aws.default` is optional. Omit it to keep AWS configured while plain `wisp`
runs without AWS access—even with only one alias. Use `wisp --aws development`
to enable access for a single run. Setting `aws.default` enables access by default.

When `profile` is set, Wisp uses that profile as the source identity for
`AssumeRole`. When it is omitted, boto3 uses its default credential chain.
Wisp makes available host environment credentials and any existing default
`~/.aws/config`, `~/.aws/credentials`, and `~/.aws/sso/cache` inputs to the
broker only. Their paths can be overridden with `host_config_path`,
`host_credentials_path`, and `sso_cache_path`; default paths that do not exist
are simply ignored.

For an SSO-backed profile, authenticate first, then verify broker access:

```sh
aws sso login --profile company-development
wisp aws check development
```

Launch the configured agent (OpenCode by default) for the current directory:

```sh
wisp
```

Select Pi for one run, or make it the default:

```sh
wisp --agent pi
```

```toml
[agent]
default = "pi"

[pi]
# config_path = "~/.pi/agent"
```

Wisp uses `$XDG_CONFIG_HOME/wisp/config.toml`, falling back to
`$HOME/.config/wisp/config.toml`. Host OpenCode config and authentication are
mounted read-only when present. For either agent, Wisp also mounts host
`$HOME/.agents/skills` read-only at the same path in the sandbox when the
directory exists. Wisp also mounts only the host Hunk
`config.toml` read-only from `$XDG_CONFIG_HOME/hunk` (or
`$HOME/.config/hunk`), leaving Hunk state files unmounted. OpenCode session
data is persisted separately for each launch directory under
`$XDG_DATA_HOME/wisp/projects`, falling back to `$HOME/.local/share/wisp/projects`.

For Pi, Wisp mounts the host `$HOME/.pi/agent` directory read-write when it
exists (or the configured `pi.config_path`). This intentionally shares Pi
credentials, settings, extensions, skills, packages, and caches. Changes made
inside the sandbox persist to that profile and can affect later Pi runs, so keep
the profile under source control or otherwise review it as appropriate. Pi
sessions and trust decisions remain Wisp-managed and project-scoped, avoiding
collisions caused by every sandbox project appearing internally under the same
workspace path. When no host Pi profile exists, Wisp uses project-local Pi
state instead. See [`docs/pi-jiti-cache.md`](docs/pi-jiti-cache.md) for the
shared compiled-extension cache design and its development constraints.

## Usage

```text
wisp [RUN_OPTIONS] [DIRECTORY]   Launch the selected agent
wisp exec [DIRECTORY] -- COMMAND
wisp hunk [DIRECTORY] [-- ARGS]
wisp agents --json
wisp aws check [ALIAS]
wisp doctor
```

Wisp allows one running sandbox per working directory (or the explicit
`DIRECTORY` argument). For example, `wisp services/api` and `wisp services/web`
can run at the same time. Both mount the full Git worktree, so file changes and
Git state are shared. Use `wisp exec services/api -- git status` to target the API
sandbox, or run `wisp exec -- git status` from `services/api`.

Common run options:

```text
--agent NAME     Select opencode or pi
--aws ALIAS       Select an AWS alias
--rebuild         Rebuild runtime images
--mount DIR       Add a read-only repository mount
--mount-rw DIR    Add a read-write repository mount
--config FILE     Use another config file
--allow-action NAME   Enable a configured host action for this run
--no-default-actions Disable host actions enabled by default
```

On native Linux Docker, [host actions](docs/host-actions.md) let the sandbox
invoke configured host scripts without receiving host credentials.

Run `wisp help` or `wisp help COMMAND` for the full command syntax.
