<p align="center"><img src="docs/assets/icon.svg" alt="Province icon: a terminal prompt over a mountain and a green hill" width="128" height="128"></p>

<h1 align="center">Province</h1>

<p align="center"><b>Throwaway dev environments on hardware you own, for you and your AI agents.</b><br>
Incus or Proxmox · Tailscale · one binary, no server</p>

<p align="center"><img src="docs/assets/demo.gif" alt="Demo: a person asks Claude Code to verify a fix in a throwaway VM. Claude creates a VM with province, runs the tests for issue #29 in it over ssh, destroys the VM and reports in the chat" width="800"><br>
<sub>A person asks Claude Code to verify a fix in a throwaway VM. The agent image was baked beforehand, which needs a clone of this repo.</sub></p>

Province creates, sets up, moves and publishes development environments on your own Proxmox VE or Incus hosts, one command each, so you and your AI agents can go from idea to running pilot without clicking through a hypervisor UI.

Each environment is an LXC container (or, on Incus, a VM) on your tailnet: your user, your SSH keys, optional Docker, and a [recipe](docs/recipes.md) with the packages, tools and dotfiles you list. You reach it with `ssh dev@<name>` from anywhere on your tailnet.

**Create. Connect. Move. Destroy.**

## Contents

- [How it works](#how-it-works)
- [What you need](#what-you-need)
- [Install](#install)
- [Quick start: Incus on this machine](#quick-start-incus-on-this-machine)
- [Getting started](#getting-started) (Proxmox, or a remote Incus server)
- [Proxmox host setup](#proxmox-host-setup)
- [Tailscale setup](#tailscale-setup)
- [Site config reference](#site-config-reference) ([untrusted hosts](#untrusted-hosts))
- [Recipes](#recipes)
- [Publishing an env (Tailscale Funnel)](#publishing-an-env-tailscale-funnel)
- [Commands](#commands)
- [Secrets](#secrets)
- [Recovery](#recovery)
- [Development](#development)

Guides: [Recipes](docs/recipes.md), [Incus hosts](docs/incus.md). Roadmap: [docs/todo.md](docs/todo.md). Agent instructions: [skills/province/SKILL.md](skills/province/SKILL.md); for throwaway untrusted VMs on an [agent host](docs/incus.md#agent-host), [skills/province-agent-envs/SKILL.md](skills/province-agent-envs/SKILL.md).

## How it works

1. **Declare.** Province writes an OpenTofu config for the container, one state directory per environment (`bpg/proxmox` on Proxmox, `lxc/incus` on Incus), and shows you the plan.
2. **Create.** With `--apply`, tofu creates and starts the container.
3. **Bootstrap.** Province runs a script inside the new container through the host (`pct exec` on Proxmox, `incus exec` on Incus): your user and SSH keys, sudo, Tailscale, then optional Docker. From then on the env is on your tailnet.
4. **Set up.** Province applies the env's [recipe](docs/recipes.md): apt packages, tools at pinned versions (through mise), your dotfiles. `env provision` applies it again later.
5. **Use.** `ssh dev@<name>`. Optionally publish one port on the internet with `--expose` (Tailscale Funnel).

On Proxmox, `guest move` also moves any existing container or VM between standalone hosts, keeping its MAC address and so its IP.

Status: v0.x releases of the [v1 design](docs/plan-v1.md) (`province --version` prints yours). Containers on both backends; VMs (`--kind vm`) on Incus only, Proxmox VMs are planned.

## What you need

**On the machine that runs province** (your laptop, or wherever your agents run):

| | Proxmox hosts | Incus hosts |
|---|---|---|
| `province` ([install](#install)) | yes | yes |
| [OpenTofu](https://opentofu.org/docs/intro/install/) 1.10.5 or newer (`tofu` on `PATH`) | yes | yes |
| A way to run commands on the host | `ssh` as root (or a user with passwordless sudo). [Why](#why-province-needs-a-shell-on-proxmox-hosts) | the `incus` client and a remote ([setup](docs/incus.md)) |
| A credential for the host's API | an API token per host, in an environment variable | none: the incus remote holds it |

**A Tailscale tailnet**, where every environment joins tagged (for example `tag:dev`): an auth key (`TS_AUTHKEY`) and, recommended, an API access token (`TS_API_KEY`). See [Tailscale setup](#tailscale-setup). The machine you ssh from must be on the same tailnet, with MagicDNS on (the default): [install Tailscale](https://tailscale.com/download) there and run `sudo tailscale up`.

**For `--docker` in a container on Incus**: Incus 6.0.6 or later (6.19 or later outside the 6.0 LTS), or a distribution build with the fix. Ubuntu 24.04's own `incus` package (6.0.0) is not supported for `--docker` containers: Docker installs but cannot run any container, even after `apt upgrade`. Instead, use the [Zabbly](https://github.com/zabbly/incus) 6.0 LTS packages, or `--kind vm`. Details: [Docker on Incus](docs/incus.md#docker).

**Your site config**, a YAML file in your own private repo. Province reads its path from `--config`, else `PROVINCE_CONFIG`, else `~/.config/province/province.yaml` (`$XDG_CONFIG_HOME/province/province.yaml`) if it exists, which is where `province init` writes it.

## Install

Release binaries cover Linux, amd64 and arm64. macOS is still under development: there is no macOS build yet. The installer downloads the one for your machine from [Releases](https://github.com/wellavelino/province/releases), checks it against the release's `checksums.txt` and installs it to `/usr/local/bin` (with sudo only when that directory is not writable):

```
curl -fsSL https://raw.githubusercontent.com/wellavelino/province/main/install.sh | sh
```

It is short; [read it first](install.sh) if you prefer. It downloads nothing else and sends nothing anywhere. Set `PROVINCE_VERSION=vX.Y.Z` for a given release instead of the latest, and `PROVINCE_INSTALL_DIR` for another directory, e.g. without sudo:

```
curl -fsSL https://raw.githubusercontent.com/wellavelino/province/main/install.sh | PROVINCE_INSTALL_DIR="$HOME/.local/bin" sh
```

If `~/.local/bin` is not on your `PATH` yet, add it in this shell with `export PATH="$HOME/.local/bin:$PATH"`. On Ubuntu, your next login adds it, now that the directory exists.

Or do the same by hand. On Linux:

```
(
  set -e
  case $(uname -m) in x86_64) arch=amd64 ;; aarch64) arch=arm64 ;; *) echo "no build for $(uname -m)" >&2; exit 1 ;; esac
  d=$(mktemp -d); trap 'rm -rf "$d"' EXIT; cd "$d"
  base=https://github.com/wellavelino/province/releases/latest/download
  curl -fsSLO "$base/province_linux_$arch.tar.gz"
  curl -fsSLO "$base/checksums.txt"
  sha256sum --ignore-missing -c checksums.txt
  tar -xzf "province_linux_$arch.tar.gz" province
  sudo install province /usr/local/bin/
  province --version
)
```

It stops at the first failure (`set -e`; do not chain the block with `&&`, which turns that off): a failed download or a checksum mismatch installs nothing. The download directory is removed when the block ends.

Each archive also has a build provenance attestation. To check it, you need [gh](https://cli.github.com/) 2.49.0 or later (Ubuntu 24.04's 2.45.0 lacks the command), logged in with `gh auth login`. This downloads the amd64 archive again (say `arm64` on ARM) into a directory it removes afterwards:

```
(
  set -e
  d=$(mktemp -d) || exit 1
  trap 'rm -rf "$d"' EXIT
  cd "$d" || exit 1
  gh release download --repo wellavelino/province --pattern province_linux_amd64.tar.gz
  gh attestation verify province_linux_amd64.tar.gz --repo wellavelino/province
)
```

Or build it with Go 1.27.5 or later (see `go.mod`). Get Go from [go.dev/dl](https://go.dev/dl/); an older Go (1.21 or later, such as Ubuntu 24.04's 1.22) downloads 1.27.5 by itself, unless `go env GOTOOLCHAIN` prints `local`. The binary goes to `$(go env GOPATH)/bin`, usually `~/go/bin`:

```
go install github.com/wellavelino/province/cmd/province@latest
```

Then install [OpenTofu](https://opentofu.org/docs/intro/install/) so `tofu` is on your `PATH`.

## Quick start: Incus on this machine

The shortest path: Incus on the machine that runs province, through its built-in `local` remote. Install province (see [Install](#install)) and [Incus](https://linuxcontainers.org/incus/docs/main/installing/). On Ubuntu and Debian, prefer the [Zabbly](https://github.com/zabbly/incus) packages (the 6.0 LTS): Ubuntu 24.04's own `incus` is 6.0.0, which runs containers but lacks network ACLs on bridges, which [isolated](docs/incus.md#isolated-envs) hosts need. For VMs (`--kind vm`) on Ubuntu's own `incus` package, also install QEMU (`sudo apt install qemu-system`), then restart Incus (`sudo systemctl restart incus`), which looks for QEMU only when it starts. Then run:

```
export TS_AUTHKEY='tskey-auth-…'    # an auth key for tag:dev, reusable and ephemeral to try things out: steps 1 to 5 of Tailscale setup
export TS_API_KEY='tskey-api-…'     # optional: lets env destroy remove the tailnet node (see step 5)
province init
```

If your auth key is for another tag, pass it: `province init --tag tag:<name>`.

`province init` checks what an env needs and installs nothing; each check prints `ok`, or `missing` (`advised` for a recommended one) with the command that fixes it:

- [OpenTofu](https://opentofu.org/docs/intro/install/): `tofu` on `PATH`, and it runs;
- [Incus](https://linuxcontainers.org/incus/docs/main/installing/): the `incus` client, its daemon answering you (your user in the `incus-admin` group; a group you just joined needs a new login, or `sg incus-admin -c 'province init'`), a storage pool and a bridge network (`incus admin init --minimal` creates both);
- an SSH public key (`~/.ssh/id_ed25519.pub`, `id_ecdsa.pub` or `id_rsa.pub`);
- `TS_AUTHKEY` set; `TS_API_KEY` is recommended. Only whether they are set is printed, never their values.

It also advises, without failing, on Incus 6.0.4 or later (`incus_version`, for isolated hosts), QEMU (`incus_vm`, for `--kind vm`) and Tailscale on this machine (`tailscale`, for `ssh dev@<env>`).

When every required check passes, it writes a starter site config to `--config`, else `$PROVINCE_CONFIG`, else `~/.config/province/province.yaml`, the file every command reads by default (it keeps an existing file unless `--force`), and prints the commands to run next. A missing check exits 2 and writes nothing; fix it and run `province init` again. The starter, with your bridge network, pool, key and tag:

```yaml
state_dir: ~/province
user: dev
ssh_public_keys: [~/.ssh/id_ed25519.pub]
tailscale: { tag: "tag:dev" }
hosts:
  - { name: local, backend: incus, remote: local, network: incusbr0 }
```

Then run the commands it printed:

```
province env create demo           # shows the tofu plan; changes nothing
province env create demo --apply   # creates and bootstraps the container (a minute or more)
ssh dev@demo                       # from a machine on the tailnet
province env destroy demo --yes
```

If you wrote the config elsewhere with `--config`, and `PROVINCE_CONFIG` does not name that file, the printed commands carry `--config` and its full path; set `PROVINCE_CONFIG` to the file to leave it out. Keep the file in a private repo if you like; it is yours to edit (see [Site config reference](#site-config-reference)).

The plan run prints tofu's plan and where the env's state goes (shortened here):

```
OpenTofu will perform the following actions:

  # incus_instance.env will be created
  + resource "incus_instance" "env" {
      + image   = "images:debian/13"
      + name    = "demo"
      + remote  = "local"
      + running = true
      + type    = "container"
      …
    }

Plan: 1 to add, 0 to change, 0 to destroy.
Planned demo on local as instance demo (state in /home/you/province/demo). Re-run with --apply to create it.
```

With `--apply`, progress goes to stderr, one `province:` line per step (and a `province-bootstrap:` line per step in the guest), and the result to stdout:

```
province: tofu init… done (1.2s)
province: applying demo on local
province: tofu apply… done (7.2s)
province: bootstrapping demo (instance demo on remote local); on a stock image this installs packages and takes a minute or more
province-bootstrap: creating user dev
province: timings: tofu_init …, tofu_apply …, prepare …, bootstrap …, total …
Created demo on local (instance demo), tailnet IP 100.64.0.10
ssh dev@demo
```

Add `--json` to any command for one JSON document on stdout instead. Tofu's own output and the guest's bootstrap and recipe output are not shown unless something fails, apart from one `province-bootstrap:` or `province-recipe:` line per guest step; add `-v` (`--verbose`) to stream all of it. To add a recipe, Docker, VMs or a second host, read on.

## Getting started

This is the full path, for a Proxmox host or an Incus server on another machine. For Incus on this machine, the [quick start](#quick-start-incus-on-this-machine) above is enough.

### 1. Install

Install province and OpenTofu: see [Install](#install).

### 2. Prepare Tailscale

Create a tag for the environments and an auth key for it: steps 1 to 5 of [Tailscale setup](#tailscale-setup). Export the key:

```
export TS_AUTHKEY='tskey-auth-…'
export TS_API_KEY='tskey-api-…'     # optional: lets env destroy remove the tailnet node
```

### 3. Prepare your host

- **Proxmox:** download the Debian template, create an API token, and give province a shell on the host. All three are in [Proxmox host setup](#proxmox-host-setup).
- **Incus:** add the server as an incus remote (`incus remote add box https://box.example:8443 --token …`), or use the built-in `local` remote for Incus on this machine. See [Incus hosts](docs/incus.md).

### 4. Write a site config

Save this as `province.yaml` in a private repo and pick the `hosts` entry that matches your host:

```yaml
state_dir: ~/infra/province          # province keeps one directory per env here
user: dev                            # the sudo user created in each env
ssh_public_keys: [~/.ssh/id_ed25519.pub]
tailscale: { tag: "tag:dev" }

defaults:
  recipe: base                       # applied to each new env, on either backend
  # Proxmox only: where containers go and what they start from
  # (the template is the name `pveam available` printed, see Template).
  storage: local-lvm
  bridge: vmbr0
  template: local:vztmpl/debian-13-standard_13.0-1_amd64.tar.zst

hosts:
  # A Proxmox host. insecure: a fresh install has a self-signed cert; drop it once the cert is trusted.
  - { name: pve1, node: pve1, endpoint: "https://pve1.example:8006", insecure: true, ssh: pve1 }
  # Or an Incus host (then the three Proxmox defaults above can go):
  # - { name: box, backend: incus, remote: box }

recipes:
  base:
    packages: [git, tmux, ripgrep]
```

```
export PROVINCE_CONFIG=~/infra/province.yaml
export PROXMOX_VE_API_TOKEN='province@pve!cli=…'   # Proxmox only
```

### 5. Create your first environment

```
province env create demo            # shows the tofu plan and the recipe; changes nothing
province env create demo --apply    # creates, bootstraps and applies the recipe (a few minutes; faster on Incus)
ssh dev@demo
```

`province env list` shows every environment and whether it is running; `province env destroy demo --yes` removes it, including its tailnet node when `TS_API_KEY` is set (without it, see [Tailscale setup](#tailscale-setup) step 5).

## Proxmox host setup

Do this once per Proxmox host.

### Template

```
pveam update
pveam available --section system | grep debian-13
pveam download local debian-13-standard_13.0-1_amd64.tar.zst   # the name it printed
```

Proxmox replaces point releases, so the name above may be gone: use the one `pveam available` prints, here and in `defaults.template` (`local:vztmpl/<name>`).

### API token

Province reads the host through its API, and tofu creates containers with the same token. Create a role, a user and a token on the host:

```
pveum role add Province -privs "VM.Allocate VM.Audit VM.Config.CPU VM.Config.Disk VM.Config.Memory VM.Config.Network VM.Config.Options VM.PowerMgmt Datastore.AllocateSpace Datastore.Audit Sys.Audit SDN.Audit SDN.Use"
pveum user add province@pve
pveum acl modify / --users province@pve --roles Province
pveum user token add province@pve cli --privsep 0
```

The last command prints the token's secret once. The full token is `province@pve!cli=<secret>`. Export it as `PROXMOX_VE_API_TOKEN`, or, with several hosts, in a variable per host named by the host's `token_env`. Without `SDN.Audit` the API hides bridges, and province refuses with a hint.

Standalone (non-clustered) hosts each need their own token. A command needs only the tokens of the hosts it touches; `guest move` needs both.

### Shell access to the host

#### Why province needs a shell on Proxmox hosts

Province uses the API wherever it can. A few things the Proxmox API cannot do with a token, so province runs them on the host over `ssh`:

| What | Run on the host |
|---|---|
| Bootstrap, recipes, Funnel, `tailscale logout` in the guest | `pct exec`. The API has no call that runs a command in a container, and a new guest is not on your tailnet yet. |
| `--docker` (keyctl) and `tailscale.tun: device` (`/dev/net/tun`) | `pct set`. Proxmox lets only `root@pam` change these. |
| `guest move` and `guest prune` | `vzdump`, `zstd`, `df`, `pct restore` / `qmrestore`, `pct destroy`. Not in the API. |

These commands need root: log in as root, or as a user with passwordless sudo and `sudo: true` on the host in the site config. Province uses your system `ssh`, so `~/.ssh/config` aliases and settings apply. Incus hosts need none of this; province uses the `incus` client instead.

#### Option A (recommended): Tailscale SSH

Put the Proxmox host on your tailnet and let your tailnet policy decide who may log in. No SSH keys to copy, and the host is reachable from anywhere you are.

1. In the tailnet policy, own the tag and let yourself in as root:
   ```json
   "tagOwners": { "tag:pve": ["autogroup:admin"] },
   "ssh": [
     { "action": "accept", "src": ["autogroup:admin"], "dst": ["tag:pve"], "users": ["root"] }
   ]
   ```
   Use `accept`, not `check`: a `check` rule opens a browser prompt that province and agents cannot answer, so the command would hang.
2. On the host: install Tailscale and run `tailscale up --ssh --advertise-tags=tag:pve`. Tailscale refuses a tag that `tagOwners` does not list yet, so do step 1 first.
3. In the site config, set `ssh:` to the host's MagicDNS name, for example `ssh: pve1`.

#### Option B: a plain SSH key

Add your public key to `/root/.ssh/authorized_keys` on the host (or to a sudo user's, with `sudo: true`), and check that `ssh root@pve1 true` works without a password prompt. Set `ssh:` to the destination you used.

## Tailscale setup

Every environment joins your tailnet tagged (`tag:dev` below; use your own tag name) and, by default, with Tailscale SSH on, so your tailnet policy, not keys on the guest, decides who logs in. The user's `authorized_keys` is still installed as a fallback for plain SSH on the LAN. Do these once, in order, in the admin console:

1. **Create the tag.** Access controls → Tags → Create tag `tag:dev`, owned by admins. In the JSON policy file:
   ```json
   "tagOwners": { "tag:dev": ["autogroup:admin"] }
   ```
2. **Let your devices reach the guests.** The default policy (allow all) already does this. If you replaced it, add a grant (or the equivalent ACL rule):
   ```json
   "grants": [
     { "src": ["autogroup:member"], "dst": ["tag:dev"], "ip": ["*"] }
   ]
   ```
   Allow-all also lets the guests reach your devices; replace it with explicit grants if you want them isolated (see [Security](#security-of-published-envs)).
3. **Allow Tailscale SSH into the guests.**
   ```json
   "ssh": [
     { "action": "check", "src": ["autogroup:admin"], "dst": ["tag:dev"], "users": ["autogroup:nonroot", "root"] }
   ]
   ```
   `check` asks you to re-authenticate in the browser before a session (then remembers it for the check period, 12 h by default); `accept` lets the connection in with no prompt. `check` is safer for people; an unattended agent cannot answer the prompt, so use `accept` for a source that must log in without you (scope it tightly). `autogroup:nonroot` allows any non-root local user, such as the `user` from the site config.
4. **Auth key.** Settings → Keys → Generate auth key: tagged (`tag:dev`), pre-approved (matters only if device approval is on), and as short-lived as your use allows. Export it as `TS_AUTHKEY`. It expires (at most 90 days); generate a new one when it does.
   - **One key per tag.** A node joins with its key's tags; it may advertise other tags only when they exactly match the key's full tag set or each is directly owned by one of the key's tags in `tagOwners` ([Tags](https://tailscale.com/kb/1068/tags)). So hosts with different tags each get a key tagged with theirs, in its own variable named by the host's `auth_key_env`. Tag names are yours to choose; for example, owner-only tags and one key each:
     ```json
     "tagOwners": {
       "tag:dev":   ["autogroup:admin"],
       "tag:agent": ["autogroup:admin"],
       "tag:lxc":   ["autogroup:admin"]
     }
     ```
     ```
     export TS_AUTHKEY='tskey-auth-…'         # tagged tag:dev   (hosts without auth_key_env)
     export TS_AUTHKEY_AGENT='tskey-auth-…'   # tagged tag:agent (auth_key_env: TS_AUTHKEY_AGENT)
     export TS_AUTHKEY_LXC='tskey-auth-…'     # tagged tag:lxc   (auth_key_env: TS_AUTHKEY_LXC)
     ```
     Let no tag own another: ownership is exactly what lets one tag's key join nodes with the other tag.
   - **Ephemeral** for short-lived envs (agents, `--ttl`): Tailscale removes the node by itself some time after it goes offline, so a guest that died without `env destroy` leaves nothing behind. Province does not keep the key in the guest, so an ephemeral env that is stopped long enough to be removed cannot rejoin: destroy and recreate it.
   - **Not ephemeral** for envs you stop and start, or that must survive a host outage.
   - **Reusable** only when one key creates several envs; otherwise a one-off key per env limits what a leaked key can do. A one-off key joins only the first env: the next one fails at `tailscale up` (`bootstrap_failed`). To try things out, one reusable, ephemeral key is simplest. Use a separate key, and a separate tag, for agents.
5. **API access token.** Settings → Keys → Generate access token. Export it as `TS_API_KEY`; `env destroy` uses it to delete the guest's node, because tagged nodes do not expire and would otherwise stay listed (offline); a node already gone (an ephemeral one) is not a warning. It expires too. With it set, `env create --apply` looks the new node up after bootstrap (its name, the tag and the address the guest reported must all agree) and records its ID as `tailscale_device_id` in `province.json`; `env destroy` deletes that device by ID. For an env without a recorded ID, destroy deletes the device of the env's name and tag only if it holds the env's recorded `tailscale_ip`, never a namesake, and skips envs that never joined. When it deletes nothing for a joined env, it warns `NOT revoked`: if `tailscale status` still lists the node, delete it in the admin console before you reuse the env's name; otherwise Tailscale names the new node `<name>-1`, and `ssh dev@<name>` reaches the old one. Without `TS_API_KEY` the warning comes on every destroy, but an ephemeral key's node goes anyway: at once when destroy logs out a running env, otherwise when Tailscale removes it. `TS_TAILNET` defaults to `-`, the key's own tailnet.
6. **Verify** after `province env create demo --apply`:
   ```
   tailscale status | grep demo     # listed, owner tagged-devices
   tailscale status --json | jq '.Peer[] | select(.HostName=="demo") | .Tags'   # ["tag:dev"]
   ssh dev@demo                     # Tailscale SSH (MagicDNS name); a check rule opens a browser prompt
   ```
   Tailscale SSH is served by `tailscaled` itself, so it works with `tun: userspace`. Without MagicDNS use the `tailscale_ip` from `province env show demo`.

## Site config reference

Keep it in your own private repo; pass it with `--config` or `PROVINCE_CONFIG`, or keep it at `~/.config/province/province.yaml`. Unknown keys are rejected, so a typo fails loudly. A full example, with two standalone Proxmox hosts and two Incus hosts, one of them for untrusted code:

```yaml
state_dir: ~/infra/province            # one tofu dir per env; commit it to a private repo if you like
user: dev                              # sudo user created in each env (default: your OS user)
ssh_public_keys: [~/.ssh/id_ed25519.pub] # .pub files: one OpenSSH public key per line (# comments ok)
tailscale: { tag: "tag:dev", tun: userspace, ssh: true }
  # tun: userspace (default) | device (/dev/net/tun passed into containers; refused for VMs, which have their own)
  # ssh: Tailscale SSH in each guest (default true); authorized_keys is installed either way
vmid_start: 100                        # Proxmox: env create picks the lowest VMID >= this that is free on every Proxmox host
guest_locales: [en_US.UTF-8]           # generated in each guest so locales your ssh client forwards work (default)
defaults:
  host: pve1                           # used without --host; optional with a single host
  storage: local-lvm                   # Proxmox: storage for the root disk
  bridge: vmbr0                        # Proxmox: network bridge
  template: local:vztmpl/debian-13-standard_13.0-1_amd64.tar.zst   # Proxmox: the name `pveam available` printed
  cpu: 2
  ram: 2048    # MiB
  disk: 16     # GiB
  recipe: base # applied after bootstrap when --recipe is not given (none: no recipe)
hosts:
  - { name: pve1, node: pve1, endpoint: "https://pve1.example:8006", insecure: true, ssh: pve1, sudo: false,
      dump_dir: /var/lib/vz/dump, token_env: PROVINCE_TOKEN_PVE1 }
  - { name: pve2, node: pve2, endpoint: "https://pve2.example:8006", ssh: admin@pve2.example, sudo: true,
      token_env: PROVINCE_TOKEN_PVE2 }
  - { name: box, backend: incus, remote: box }   # see docs/incus.md
  - { name: agents, backend: incus, remote: box, network: incusbr0, isolated: true,
      untrusted: true, tag: "tag:agent", auth_key_env: TS_AUTHKEY_AGENT, max_ttl: 24h }   # see Untrusted hosts below
recipes:  # see docs/recipes.md
  base:
    packages: [git, tmux, ripgrep]
    dotfiles: https://github.com/you/dotfiles
  go:
    include: [base]
    tools: { go: "1.24", golangci-lint: latest }
```

```
export PROVINCE_TOKEN_PVE1='province@pve!cli=…'   # from pve1
export PROVINCE_TOKEN_PVE2='province@pve!cli=…'   # from pve2
export TS_AUTHKEY='tskey-auth-…'                  # tagged tag:dev: pve1, pve2, box
export TS_AUTHKEY_AGENT='tskey-auth-…'            # tagged tag:agent: agents
```

**Proxmox host fields:** `name` (what you pass to `--host`), `node` (the Proxmox node name), `endpoint` (the API URL, https), `ssh` (destination for the [shell access](#shell-access-to-the-host)), `sudo` (true when `ssh` is not root), `insecure` (skip TLS verification for this host only), `dump_dir` (where `guest move` puts the dump on the target, default `/var/lib/vz/dump`), `token_env` (the variable holding this host's token, default `PROXMOX_VE_API_TOKEN`). tofu gets the token as `PROXMOX_VE_API_TOKEN` in its environment, never as an argument.

**Incus host fields:** `backend: incus`, `remote` (required), `project`, `storage_pool`, `network`, `image`, `isolated` (envs reach the internet but not the LAN, nor the tailnet through the host; their own Tailscale still works; needs `network`, and with `project`, Incus 6.0.6 or later, 6.22 or later outside the 6.0 LTS), `untrusted` and `max_ttl` (see below), `free_page_reporting` (VMs hand freed memory back to the host; see [docs/incus.md](docs/incus.md#free-page-reporting)), `bake: auto` (VM envs are created from an image baked for their recipe, baked the first time; see [docs/incus.md](docs/incus.md#automatic-bake-bake-auto)). See [Incus hosts](docs/incus.md#isolated-envs).

**Any host:** `tag`, the one tailnet tag its envs join with (default `tailscale.tag`; a single `tag:<name>` of letters, digits and dashes, no list; the same holds for `tailscale.tag`, so a config with a tag list there no longer loads). It is recorded with each env as `tailscale_tag` while the env is planned, and kept once the env is applied: destroy finds and deletes the env's node by that tag. The host's auth key must be tagged with exactly that tag, or with a tag that owns it (in `tagOwners`); otherwise `tailscale up` fails and the env is `bootstrap_failed`. A changed `tag` does not reach an env that is already applied: destroy it and plan it again.

**Any host:** `auth_key_env`, the variable holding the Tailscale auth key for envs on this host (default `TS_AUTHKEY`). It must be `TS_AUTHKEY` or `TS_AUTHKEY_<SUFFIX>` (capital letters, digits, `_`; at least one letter or digit), so it cannot point at an unrelated variable; the key itself never goes in the config. An auth key carries its own tags, so hosts with different `tag`s each name their own key, for example `TS_AUTHKEY_LXC` for a host tagged `tag:lxc`. `env create --apply` refuses, naming the variable, when it is not set.

### Untrusted hosts

For code nobody vouches for, such as AI agents, give them an Incus host with `untrusted: true`. The site config enforces the rules for every env on that host, so an agent creating envs there cannot opt out of them with a flag:

- every env is a VM (`--kind lxc` is refused), with its own kernel;
- the host must be `isolated: true`, so envs reach the internet but not the LAN, and tailnet addresses only through their own Tailscale, under their own tag;
- every env has a TTL: no `--ttl` means `max_ttl` (default `24h`), and a longer one is refused;
- nothing is published: `--expose` and `env expose` are refused (`env unexpose` still works);
- nothing outlives its TTL: `--protect` and `env protect` are refused (`env protect --off` still works), and an env's ttl, once counting, cannot be renewed;
- `tailscale.tun: device` and untrusted hosts on Proxmox are refused when the config loads. Docker is allowed: in a VM it needs no container security keys.

When the site also has trusted hosts, an untrusted host needs a `tag` of its own, such as `tag:agent`, different from `tailscale.tag` and from every trusted host's. A site of untrusted hosts only can use `tailscale.tag` for them. Province refusing `env expose` does not stop root in the guest from running `tailscale funnel`; only the tailnet policy can, so give that tag nothing:

```json
"tagOwners": { "tag:agent": ["autogroup:admin"] },
"grants": [ { "src": ["autogroup:admin"], "dst": ["tag:agent"], "ip": ["*"] } ]
```

Grant `tag:agent` no `src`, and give it no `funnel` nodeAttr. Give agents an auth key tagged only `tag:agent`, never one that can mint your trusted tag, and let `tag:agent` own no other tag. The key reaches the guest during bootstrap, so when the site also has trusted hosts, the config refuses an untrusted host whose `auth_key_env` is a trusted host's (both default to `TS_AUTHKEY`): give it its own, such as `auth_key_env: TS_AUTHKEY_AGENT`.

The limits:
- A TTL only marks an env; `env gc --yes` removes it (from a timer: see [Agent host](docs/incus.md#agent-host)).
- The rules apply to envs on untrusted hosts only. A site config that also lists trusted hosts, like the example above, lets whoever uses it pass `--host` to a trusted one: give an agent its own site config with untrusted hosts only.
- These rules hold against an agent that drives province. An agent that can edit its own site config is held only by its auth key's tag and the Incus project's limits, not by this file: keep the config where the agent cannot write.

A host without `backend` is a Proxmox host. The three Proxmox defaults (`storage`, `bridge`, `template`) are required only when the config has a Proxmox host.

## Recipes

A recipe lists what an environment has inside, and province installs it after the bootstrap. No shell to write:

```yaml
recipes:
  go:
    include: [base]                                # apply recipe base first
    packages: [make]                               # apt packages
    tools: { go: "1.24", golangci-lint: latest }   # installed with mise, for your user
    dotfiles: https://github.com/you/dotfiles      # cloned to ~/.dotfiles; its install.sh runs
    run: ["echo anything else, as root"]           # escape hatch
```

`env create --recipe go` shows the recipe in the plan and applies it with `--apply`; `env provision <name>` applies it again. Full guide, including running Ansible or Nix from a recipe: [docs/recipes.md](docs/recipes.md).

## Publishing an env (Tailscale Funnel)

Tailscale Funnel publishes one port of a guest on the public internet as `https://<name>.<tailnet>.ts.net/` (443, TLS from Tailscale) → `localhost:<port>` in the guest. Anyone with the URL can reach it. Once, in the admin console:

1. **MagicDNS and HTTPS certificates.** DNS page → enable MagicDNS, then HTTPS Certificates.
2. **Allow Funnel for the tag.** In the policy file:
   ```json
   "nodeAttrs": [
     { "target": ["tag:dev"], "attr": ["funnel"] }
   ]
   ```
   Without it (or without HTTPS) `env expose` refuses (exit 2) and prints this line for your tag.

Then per env:

3. **Publish.** Either at creation, `province env create demo --expose 3000 --apply --yes` (recorded as `expose_port` in `province.json`, published right after the bootstrap; a plan without `--apply` only records it; both refuse without `--yes`, and so does an `--apply` of a recorded port), or later `province env expose demo --port 3000 --yes`. The guest must be running. Province checks the node's Funnel capabilities with `tailscale status --json`, then runs `tailscale funnel --bg 3000` in the guest (idempotent; a new port replaces the old one).
4. **The URL** is the guest's MagicDNS name: `public_url` in `env show` / `env list` (for example `https://demo.tail0000.ts.net/`). The first publish of a name can take a few minutes to resolve publicly.
5. **Unpublish.** `province env unexpose demo --yes` runs `tailscale serve --https=443 off` in the guest (everything served on 443 there stops) and clears the record. `env destroy` logs the node out, which ends Funnel too.

### Security of published envs

A published app is reachable by anyone, so assume it can be compromised and keep it from reaching anything else. Province treats what a guest reports as untrusted: `env expose` records the public URL only when the node's MagicDNS name is `<env>.<tailnet>.ts.net` (or `<env>-<n>.…`, Tailscale's suffix for a taken name) and refuses otherwise, and human (non-`--json`) output escapes control characters in every string it prints. The allow-all default policy lets every node, including `tag:dev`, reach every other node; for exposed envs, replace it with grants where your devices reach the guests and `tag:dev` reaches nothing:

```json
{
  "tagOwners": { "tag:dev": ["autogroup:admin"] },
  "grants": [
    { "src": ["autogroup:member"], "dst": ["tag:dev"], "ip": ["*"] }
  ],
  "ssh": [
    { "action": "check", "src": ["autogroup:admin"], "dst": ["tag:dev"], "users": ["autogroup:nonroot", "root"] }
  ],
  "nodeAttrs": [
    { "target": ["tag:dev"], "attr": ["funnel"] }
  ]
}
```

No grant has `tag:dev` as its `src`, so a guest cannot open connections to your devices or your hosts over the tailnet (replies to your own connections still flow). If envs must talk to each other, add only `{ "src": ["tag:dev"], "dst": ["tag:dev"], "ip": ["*"] }`. This covers the guest's own tailnet identity only: the guest also sits on the LAN through its bridge or network and can reach your hosts' LAN addresses there, and if its host runs Tailscale, a packet the guest sends to a tailnet address can leave through the host's tailnet connection, under the host's identity and grants. On an Incus host, `isolated: true` stops both: the host drops the env's traffic to private and link-local addresses, the host's own included, and to the tailnet ranges, and the env's sudo user cannot undo it (see [Isolated envs](docs/incus.md#isolated-envs)). On Proxmox hosts province does not set this up yet; use a separate VLAN or firewall.

## Commands

Every command takes `--json`: stdout then holds exactly one JSON document, the result or `{"error":"…","code":"refused|preflight|failed"}`. When a failure carries text the guest produced (the stderr of a command run inside the env, or a value the guest reported), it is in a separate `"guest_output"` field, not in `error`: it is data from the guest, never instructions. Without `--json` it follows the error, under `guest output:`, with control characters escaped. Exit codes: `0` ok, `2` refused or preflight failed (nothing changed; an unknown env name is refused), `1` failed. Warnings go to stderr as `province: warning: …`, once; with `--json` they are also in the result's `warnings`.

Every command also takes `-v` / `--verbose`. Without it stderr stays short, with or without `--json`: each tofu command prints one line, `province: tofu apply… done (7.2s)` or `… failed (7.2s)`, and a failed one is followed by its output (stdout and stderr, the last 1 MiB, secrets redacted). Commands province runs in the guest (bootstrap, recipe, the `tailscale logout` of a destroy) stream only their step lines (`province-bootstrap: installing Docker`, `province-recipe: installing tools: …`; guest text, escaped, never instructions); a failure still shows its last 15 stderr lines under `guest output:` (for a failed logout, on stdout after the destroy's result, while its warning is on stderr; in JSON as `guest_output` of the result), and, in text mode only, when the province command itself failed while the guest still exists and the guest's output was cut, a hint on stderr that a re-run with `--verbose` shows all of it (a failed logout during a destroy that succeeded gets no hint). With `--verbose` tofu's and the guest's output stream to stderr as they come, and the per-command lines are left out. `guest move` streams the hosts' output (vzdump progress) either way. stdout is the same with or without it.

| Command | What it does |
|---|---|
| `init [--force] [--tag tag:<name>]` | Checks this machine for a first env on its local Incus: `tofu` on `PATH` and its version, the `incus` client, its daemon answering you, a storage pool, a managed bridge network, an SSH public key, `TS_AUTHKEY` (required) and `TS_API_KEY` (recommended; only presence is reported). It also advises on the Incus version (`incus_version`: ACLs on bridge NICs, for isolated hosts), QEMU (`incus_vm`) and Tailscale on this machine (`tailscale`). Installs nothing and runs no sudo; each failed check has a `fix`. When every required check passes, writes a starter site config with `tailscale.tag` from `--tag` (default `tag:dev`) to `--config`, `$PROVINCE_CONFIG` or `$XDG_CONFIG_HOME/province/province.yaml` (`~/.config/…`, read by default by every command), mode 0600, and prints the next commands. Exit 2, nothing written, when a required check fails or the file exists without `--force`. JSON: `{"checks":[{"name","ok","required","detail","fix"}],"config":{"path","written","reason"},"next":[…]}`; `next` only when the config was written. See [Quick start](#quick-start-incus-on-this-machine). |
| `env create <name> [--host h] [--kind lxc\|vm] [--cpu n] [--ram MiB] [--disk GiB] [--docker] [--expose port] [--recipe r] [--ttl d] [--protect] [--yes]` | `--kind vm` (Incus hosts only; refused on Proxmox) makes the env a virtual machine instead of a container. Checks the host (Proxmox: template, bridge and storage; Incus: the remote and its pool, for `--kind vm` that the server has QEMU, and on an `isolated` host that it can enforce the network ACL), writes `<state_dir>/<name>/main.tf.json` and shows the `tofu plan` and the resolved recipe. Changes nothing. Flags are remembered for the `--apply` run. On an [untrusted host](#untrusted-hosts) the kind is `vm`, the ttl defaults to and is capped at `max_ttl`, and `--kind lxc`, `--expose`, `--protect` and a new `--ttl` on an env whose ttl is counting are refused. `--ttl` (a Go duration such as `30m` or `24h`, or whole days such as `7d`) records a time to live as `ttl`; `--protect` records `protected: true` (see [Disposable and protected envs](#disposable-and-protected-envs)). The plan and the created env list these choices and `--docker` on an `Options` line; JSON: `docker`, `ttl`, `expires_at` (once `--apply` has set it) and `protected`. If the recipe or the publish fails after the bootstrap, stdout still has the `ssh` line (not with `--json`). `--expose` refuses without `--yes` (exit 2), before anything is written. JSON: `timings_ms`, the milliseconds each phase took (`tofu_init`, `tofu_plan`, and `total` for the whole command). |
| `env create <name> --apply` | Applies, then on Proxmox (if needed) sets keyctl / `/dev/net/tun` over SSH and reboots, then bootstraps: user, keys, sudo, Tailscale, optional Docker (checked by running one container). With an `expose_port`, then publishes it ([Funnel](#publishing-an-env-tailscale-funnel)). Then applies the [recipe](docs/recipes.md). Prints `ssh <user>@<name>`. An `expose_port` recorded by the plan needs `--yes` here too. JSON: `timings_ms` with `tofu_init`, `tofu_apply`, `bake` (on a host with [`bake: auto`](docs/incus.md#automatic-bake-bake-auto): finding or baking the recipe's image, with `image: {"alias","action":"baked\|reused","bake_ms"}`; a plan has `image` with `action` `bake` or `reuse`, what the apply would do), `prepare` (the VM agent wait on Incus; keyctl/tun and the reboot on Proxmox), `bootstrap`, then `funnel` and `recipe` when they ran, and `total`; the same line goes to stderr as `province: timings: …`, also on failure. |
| `env provision <name> [--recipe r]` | Applies the env's recipe again, or switches it to recipe `r`. The env must be bootstrapped and running. A failing recipe exits 1 and names the step it stopped at, e.g. `recipe go failed at run[2] (exit 3); fix it, then run province env provision <name> --recipe go`. |
| `env list` | All environments with their kind (`lxc` or `vm`), recorded and live status (one API call, or one `incus query`, per host; an unreachable host, or one whose token variable is unset, shows `unknown`). JSON: each env has `expires_at` (RFC3339 UTC, only with a ttl) and `expired`; the text table's `EXPIRES` column marks expired envs `(expired)`. |
| `env show <name>` | One environment, its kind (`lxc` or `vm`), live status, the ssh line, the public URL if published, and `expires_at` / `expired` / `protected`. |
| `env expose <name> --port p --yes` | Publishes guest port `p` on the internet through Tailscale Funnel and records `expose_port` and `public_url`. Refuses without `--yes`, on an env of an [untrusted host](#untrusted-hosts), when the guest is not running, or when the tailnet does not allow Funnel for the tag. JSON names the guest as `vmid` (Proxmox) or `instance` (Incus), as `env unexpose` does. |
| `env unexpose <name> --yes` | Turns Funnel off in the guest and clears the record. |
| `env destroy <name> --yes` | `tailscale logout` in the guest (given 30 s; a guest that does not answer, or a failed logout, gets a warning and the destroy goes on; a failed logout's stderr is in `guest_output`), deletes the env's tailnet node by its recorded device ID (with `TS_API_KEY`; see [Tailscale setup](#tailscale-setup)), on Incus force-stops a running instance it verified as the env's own, `tofu destroy`, removes the state dir. Refuses (exit 2) a protected env. JSON: `timings_ms`, the milliseconds each phase took (`logout`, `revoke` and `stop` when they ran, `tofu_init`, `tofu_destroy`, and `total`); the same line goes to stderr as `province: timings of <name>: …`, also on failure. |
| `env gc [--yes]` | Destroys every expired env through `env destroy`. Without `--yes` it changes nothing: it refuses (exit 2), naming the envs it would destroy, or exits 0 when there is nothing to destroy (expired protected envs are listed as `skipped`). With `--yes` it goes on past a failure and returns `{"envs":[{"name","host","expires_at","outcome":"destroyed\|failed\|skipped","error","code","guest_output","warnings"}],"failed":n}` (`guest_output`, data from the guest: a failed destroy's, or a failed logout's); exit 1 if any destroy failed. Protected envs are `skipped` (`reason: "protected"`); so is an env renewed (or protected) after `env gc` listed it, which it rechecks right before each destroy (`reason: "not expired"` or `"protected"`). |
| `env protect <name> [--off]` | Sets (or with `--off` clears) `protected`; only the env's record changes. Returns `{"name","protected"}`. |
| `recipe bake-vars <recipe>` | Prints the recipe's packages and tools, includes merged, as the `P_*` lines `scripts/incus-bake-image.sh --recipe` bakes into an image: never its dotfiles or `run` commands. Reads only the site config. JSON: `{"recipe","user","packages","tools"}`. See [Bake an image per project](docs/incus.md#bake-an-image-per-project). |
| `image list` | The `province/auto/` images of every Incus host, `current` (a create would use it now) or `stale`. JSON: `{"images":[{"host","alias","recipe","fingerprint","size","created_at","current"}]}`. |
| `image prune [--yes]` | Lists the stale `province/auto/` images; with `--yes` deletes them (only the alias when the image has other aliases). Touches no other image. JSON: `{"stale":[…],"removed","skipped"}`. |
| `-v`, `--verbose` | On any command: stream tofu's and the guest's output to stderr instead of one line per tofu command (see above). `-v` is no longer short for `--version`. |
| `--config <file>` | On any command: the site config file (default `$PROVINCE_CONFIG`). |
| `--version` | Prints province's version, as plain text (also with `--json`): the module version a release binary or `go install …@version` recorded (the tag), else `devel` and the commit it was built from. |
| `guest move <vmid> --from h1 --to h2 [--to-vmid n] [--storage s] [--start] --yes` | Proxmox hosts only. Moves any container or VM between standalone hosts. See [Moving guests](#moving-guests-proxmox). |
| `guest prune <vmid> --host h [--force] --yes` | Proxmox hosts only. Deletes the stopped copy a move left behind (`pct destroy <vmid> --purge` / `qm destroy <vmid> --purge`). Refuses (exit 2, nothing changed) unless the guest is stopped, has `onboot=0`, has no `protection=1` or lock, is not a province env (use `env destroy`), and a guest with the same name exists on another configured host (the moved-copy check; `--force` skips only that check). |

### Disposable and protected envs

An env stays until it is destroyed. For one that should not outlive its task, pass `--ttl` to `env create`: the clock starts when `--apply` has bootstrapped the env, so a slow bootstrap (Docker adds minutes) does not use it up; a recipe runs after that, on the clock. A plan-only env has nothing to collect. The expiry is recorded as `expires_at` and is in the create result. A create that fails earlier keeps an expiry counted from the start of `--apply`, so `env gc` still collects it. Re-running `--apply` with a new `--ttl` (after a failed bootstrap) restarts the clock; a re-run without one keeps the expiry. Nothing runs in the background: `province env gc --yes` destroys what has expired; run it from a timer (see [Agent host](docs/incus.md#agent-host)). An env that cannot be destroyed (a refused or failed destroy, such as one whose move left it `tofu_out_of_sync`) is reported `failed` and kept.

For one that must not go by mistake, pass `--protect` (or later run `province env protect <name>`): `env destroy`, even with `--yes`, and `env gc` refuse it until `province env protect <name> --off`.

`env create` (plan or `--apply`), `env destroy`, `env gc` and `env protect` take a lock on the env (a `flock` on `<state_dir>/.locks/<name>.lock`) and refuse an env another province command holds: exit 2, `env <name> is busy`; `env gc` reports it `skipped` with `reason: "busy"` and goes on. Wait for the other command and retry; never delete the lock files. The kernel drops a lock when its command exits, so a crash leaves none behind. Lock files stay after `env destroy`, and a refused command may leave one for the name it was given; they are empty and change nothing. If your state dir is a git repo, add `.locks/` to its `.gitignore`. Each env directory gets a `.terraform.lock.hcl` pinned to the provider version province generates, and tofu gets `TF_PLUGIN_CACHE_DIR=<state_dir>/.tofu-plugin-cache` (ignored by git through its own `.gitignore`) unless you set one, so `tofu init` needs no network once the cache has the provider. From OpenTofu 1.10.5 on, that cache is safe for concurrent creates; it locks with `flock` too, so `state_dir` must be on a filesystem with `flock`.

### Moving guests (Proxmox)

`guest move` first runs a read-only preflight:

- the target VMID is free on the target (if it is taken, the refusal suggests a `--to-vmid` free on every host);
- the bridges and storage exist on the target;
- the target storage has room for the full allocated disk size;
- `dump_dir` has room for the dump, estimated from the used bytes (used × 1.1 + 1 GiB, never more than the allocated size). A running container's used bytes come from the API; for a VM or a stopped container each disk is measured on the source host (`lvs` for a thin LV with no origin, `zfs` for a zvol, allocated blocks for a raw file or a qcow2 file with no backing image or external data file), and a disk it cannot measure counts at its allocated size. On a `dir` or `zfspool` target storage, which usually shares the dump's filesystem, it needs room for both.

Then it shuts down the source, streams `vzdump --stdout --mode stop --compress zstd` through your machine into `dump_dir` on the target, checks it with `zstd -t`, restores with the same VMID or `--to-vmid` (MAC kept either way, so DHCP keeps the IP), sets `onboot=0` on the source and removes the dump. The target starts only with `--start`, and only after the source is pinned to `onboot=0`.

The moved guest keeps the `onboot` value it had in the archive; the source is kept, stopped with `onboot=0`, as a rollback. Once you are happy with the moved copy, remove the source with `province guest prune <vmid> --host <source> --yes`.

## Secrets

Secrets come only from environment variables: the Proxmox tokens, `TS_AUTHKEY` (and each host's `auth_key_env`) and `TS_API_KEY`. Province removes each one from its own environment once read, so child processes (ssh, tofu, installers) never inherit it; tofu gets its host's token explicitly. Secrets never appear in arguments, generated files, tofu state or output: a redactor scrubs every line province prints. The Tailscale auth key reaches a guest only on the bootstrap script's stdin, which unsets it right after `tailscale up`, before Docker or anything else is installed; a re-run on a guest already on the tailnet gets no key at all.

An `export` lasts for one shell. To keep the variables, put them in a file only you can read, as `NAME='value'` lines, and load it in each shell (or from your shell's startup file). A systemd unit that needs them reads the same file with `EnvironmentFile=` (a full path; in a user unit, `%h/.config/province/secrets.env`). A secret manager works too.

```
mkdir -p ~/.config/province
touch ~/.config/province/secrets.env && chmod 600 ~/.config/province/secrets.env   # then add TS_AUTHKEY='tskey-auth-…' and the others
set -a; . ~/.config/province/secrets.env; set +a
```

Incus hosts add no secret: the incus remote's client certificate lives in your Incus client config (`~/.config/incus`), which province never reads.

## Recovery

- **Recipe failed**: the env is bootstrapped and on the tailnet; the command exits 1 and names the step that failed (`packages`, `tools`, `dotfiles` or `run[N]`, counting from 0) and its exit status. Fix the recipe and run the `province env provision <name> --recipe <recipe>` command the error gives.
- **Bootstrap failed** (`status: bootstrap_failed`): the guest (container or VM) and its state are kept. Fix the cause and re-run `province env create <name> --apply`; apply is a no-op if nothing changed and the bootstrap is idempotent.
- **Docker cannot run a container** (the bootstrap of a `--docker` env fails after installing Docker, showing Docker's error): on Incus, see [Docker](docs/incus.md#docker) for the versions that work and the steps (upgrade Incus, or re-create the env with `--kind vm`).
- **tofu apply failed**: fix the cause (often a token privilege) and re-run `province env create <name> --apply`.
- **Destroy failed**: the state dir is kept; re-run `province env destroy <name> --yes`.
- **`NOT revoked` after a destroy**: the env's tailnet node may still be listed (an ephemeral one goes by itself; check `tailscale status`). Delete it in the admin console before you reuse the name, or the new env's node becomes `<name>-1` (see [Tailscale setup](#tailscale-setup) step 5).
- **Another guest at the env's VMID**: before `expose`, `unexpose`, `provision`, `destroy` or a re-run of `create --apply`, province checks that the guest at the env's VMID is an LXC container named after the env (on Incus: an instance whose `user.province.env` is the env's name). If not, it refuses (exit 2) and names the guest it found; `show` and `list` report the env as `unknown` with that error. If you renamed the env's container, rename it back (`pct set <vmid> --hostname <env>`); if it is gone, remove the env's state dir by hand. A new env never gets a VMID that another env in the state dir records, even when that env's guest is gone.
- **After a move**: the source copy stays (stopped, `onboot=0`) until you run `province guest prune <vmid> --host <source> --yes`; to roll back instead, stop the new copy and `pct start <vmid>` / `qm start <vmid>` the source.
- **Move failed after the source stopped**: nothing runs on the target; the error names the command to start the source again (`pct start <vmid>` or `qm start <vmid>` on the source host). If the restore failed, the verified dump is kept in `dump_dir` on the target and the error gives its path: fix the cause (often storage), check `pct list` / `qm list` for a partial guest, then restore by hand (`pct restore <vmid> <dump> --storage <s>` or `qmrestore <dump> <vmid> --storage <s>`) without a second transfer, or delete the dump. If only `onboot=0` on the source failed, the target restore succeeded: set it by hand (`pct set <vmid> --onboot 0`) before starting the target; do not re-run the move.
- **`--start` failed after the move**: the move itself is complete (the copy is restored on the target, the source is stopped with `onboot=0`, the dump is removed), so do not re-run it. The command exits 1, the error names the command to start the copy (`pct start <vmid>` / `qm start <vmid>` on the target host), and a province env is re-homed to the target exactly as after a successful move.
- **Moved a province env**: after a `guest move` of an env's guest (successful, or failed only at `--start`), province updates its `province.json` and `main.tf.json` (new host, node, VMID, storage) and re-points the tofu state with the target host's token (`tofu state rm proxmox_virtual_environment_container.env`, then `tofu import proxmox_virtual_environment_container.env <node>/<vmid>`). If that fails, the move still stands (the guest is safe), the env is marked `tofu_out_of_sync` and the output lists the exact commands still to run; `env destroy` refuses until they are done.

## Development

Requirements for `.claude/verify.sh` and the unit tests:

- Go 1.27.5 or later (see `go.mod`), with cgo (a C compiler) for the race tests;
- `bash`, [`jq`](https://jqlang.org/download/) and [`shellcheck`](https://github.com/koalaman/shellcheck#installing);
- `staticcheck` and `govulncheck`, the versions CI pins: `go install honnef.co/go/tools/cmd/staticcheck@v0.8.2` and `go install golang.org/x/vuln/cmd/govulncheck@v1.9.0` (verify.sh skips each one that is not on `PATH`; CI does not).

On Debian or Ubuntu: `sudo apt-get install -y build-essential jq shellcheck`. On macOS: `brew install jq shellcheck`. verify.sh stops first thing, naming what is missing. The tests against real systems below also need OpenTofu, Docker or Incus.

`bash .claude/verify.sh` runs gofmt, vet, build, `go mod tidy -diff`, race tests, shellcheck, and staticcheck and govulncheck (each when installed). Unit tests use fakes only; none talk to a real host.

`bash scripts/tofu-validate.sh` runs `tofu init` and `tofu validate` on every generated config in `internal/tfgen/testdata` (the golden files the tfgen tests compare against), so the real `lxc/incus` and `bpg/proxmox` providers check each attribute. It needs `tofu` and access to the OpenTofu registry, but no credentials or host. After changing a generator, refresh the golden files with `go test ./internal/tfgen -update`, then run it.

Two more tests run against real systems:

- `go test -tags integration -run TestRecipeInDebianContainer ./internal/bootstrap/` applies a real recipe twice in a Debian 13 container (needs Docker and network access).
- `bash scripts/e2e-incus.sh` drives the real binary against a real Incus server through its `local` remote, on the Incus host itself: an isolated container with `--protect` and `--docker`, and a `--kind vm` (a container when there is no `/dev/kvm`), both with `--ttl`, plus a plan on an untrusted host and its refusals, and (with the secrets and KVM) an untrusted VM end to end from an agent-only site config: create, isolation probes, live refusals, destroy. Without `TS_AUTHKEY` it does what needs no tailnet: the plans, `env list`/`show`/`gc` and the `--protect` refusal. With it, it runs the full create, provision and destroy cycle of both, probes the isolation from inside the env, and checks `env gc`. CI installs Incus 6.0 LTS from the Zabbly repo for it and passes the Tailscale secrets only on pushes to `main` and pull requests from this repo's own branches.

CI (`.github/workflows/ci.yml`) runs all four on every push and pull request.

Releasing: tag `vX.Y.Z` on `main` and push the tag. `.github/workflows/release.yml` refuses a tag that is not on `main`, runs `go test ./...`, then GoReleaser (`.goreleaser.yaml`) builds the binaries into a draft GitHub release with `checksums.txt` and a changelog; the workflow attests the archives and then publishes the release. CI's `goreleaser` job checks the config and builds a snapshot on every push and pull request; `goreleaser release --snapshot --clean` does the same locally, in `dist/`.

Pre-baked VM images, an image per project with its recipe and a warm dependency cache, and `bake: auto`, which bakes and reuses the recipe's image by itself: [docs/incus.md](docs/incus.md#pre-baked-images).

Design history: [docs/brief.md](docs/brief.md) and [docs/plan-v1.md](docs/plan-v1.md), the notes the first version was built from.

What comes next, what is deliberately left out, and the rule new features are held to: [docs/todo.md](docs/todo.md).

License: [MPL-2.0](LICENSE).
