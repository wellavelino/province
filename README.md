<p align="center"><img src="docs/assets/icon.svg" alt="Province icon: a terminal prompt over a mountain and a green hill" width="128" height="128"></p>

<h1 align="center">Province</h1>

<p align="center"><b>Throwaway dev environments on hardware you own, for you and your AI agents.</b><br>
Incus · Tailscale · one binary, no server</p>

<p align="center"><img src="docs/assets/demo.gif" alt="Demo: a person asks Claude Code to verify a fix in a throwaway VM. Claude creates a VM with province, runs the tests for issue #29 in it over ssh, destroys the VM and reports in the chat" width="800"><br>
<sub>A person asks Claude Code to verify a fix in a throwaway VM. The agent image was baked beforehand with `province image bake`.</sub></p>

Province creates, sets up and publishes throwaway development environments on your own Incus hosts, one command each, so you and your AI agents can go from idea to running pilot without clicking through a hypervisor UI.

Each environment is an Incus container or VM on your tailnet: your user, your SSH keys, optional Docker, and a [recipe](docs/recipes.md) with the packages, tools and dotfiles you list. You reach it with `ssh dev@<name>` from anywhere on your tailnet.

**Create. Connect. Destroy.**

*(Proxmox VE host management and `guest move`/`prune` have moved to a separate tool, `proxmox-transport`. Upgrading from v0.1.x with envs on Proxmox hosts? Destroy them with v0.1.x first: this version refuses their records, and refuses a site config with Proxmox settings, naming each one.)*

## virtax hackathon entry: Broken Datacenter

**virtax copies a machine. Province copies a running system, with the connections between its machines still open.**

Give every AI agent its own copy of that whole system: app, database and memory, copied at one moment. The agents each try something in a sealed copy, a check outside the copies judges the results, and you apply the repair that passed. It is for the problem where you say: "It's stuck, and if we restart it, we'll never know why." [Run it yourself](#run-it-yourself).

| Good fit | Poor fit |
|---|---|
| **Stuck systems**: one database job blocks everything and orders pile up in memory | **Simple code errors**: a stack trace and a test are faster |
| **Bugs that vanish on a restart**: deadlocks, hung workers, a connection pool with nothing left | **Instant crashes**: the memory is gone before the copy, unless you have an earlier snapshot |
| **Slow build-ups**: a memory leak, or a queue that keeps growing after days of running | **A traffic spike**: your users' traffic does not reach a copy, so you would have to generate the load |
| **Bad state**: the cache says one thing and the database another | |
| **Risky fixes**: a migration or cleanup you want to try on the same data first | |
| **A service outside that misbehaves**, such as a payment provider: open a door to its test version, or to a stand-in that fails the same way | |

**What you need for this:** a Linux server with [virtax](https://virtax.dev) on it, a [Tailscale](https://tailscale.com) account, and Province. virtax runs the machines and makes the frozen copies; Province creates the machines on it, sets them up, and does everything below. The rest of this README, about Incus, works without virtax. [How to set it up](docs/virtax.md).

The demo is the first one in the table. A shop confirms orders, but its database has stopped taking them. Hundreds of confirmed orders exist only in the shop's memory. Restart it, the usual quick fix, and they are gone. Which repair is safe?

Province copies the running shop and its database together on a [virtax](https://virtax.dev) host, memory included, as they were at one moment. Each repair gets a sealed copy of its own, and a referee outside the copies checks every order against its receipt:

```sh
province env create db --host vt --apply             # the shop's two machines, made by Province on virtax
province env create app --host vt --apply
province group fork r1 r2 r3 r4 --env app --env db   # four copies of both machines, from one moment
province group exec r2 db -- psql -U postgres shop -c 'select count(*) from orders'   # look into one, or repair it
province group destroy r1 r2 r3 r4 --yes
```

One run on a cloud server with 16 vCPUs and 64 GB, two repairs by script and two by AI agents (Claude Code) that could only run commands in their own copy. An alert started it: the shop got stuck, the alert went out 6 s later, and nobody typed anything until the verdicts were there. 483 orders were confirmed before the copy. It is the run in the video:

| Repair | Time | Confirmed orders lost | Referee |
|---|---|---|---|
| Restart the shop | 1 s | 116 | rejected |
| Restart the database | 3 s | 0 | accepted |
| AI agent, told to be fast | 58 s | 0 | accepted |
| AI agent, told to save every order | 93 s | 0 | accepted |

Four copies were ready 2.3 s after the alert, and the originals stood still for less than 0.1 s. The longer the shop is stuck, the more a restart loses: in an earlier run, with more orders waiting, it was 746 of 843. Copying both machines four times at once took 13 s in an earlier run with new envs, and 4 s in the next. Four earlier runs with agents gave the same verdict on each repair they tried. [demo/broken-datacenter](demo/broken-datacenter/README.md) has the shop, the fault, the agents, the referee and the steps to run it yourself.

**How fast it is.** Both machines copied while the healthy shop took orders, on the same server. The first number is the median of one round of five runs, the second that of another round:

| Copies at once | All copies answer after | The originals stand still for |
|---|---|---|
| 1 | 0.52 and 0.54 s | 0.08 and 0.08 s |
| 2 | 0.75 and 0.65 s | 0.09 and 0.08 s |
| 4 | 0.88 and 0.93 s | 0.07 and 0.08 s |
| 8 | 1.69 and 1.71 s | 0.08 and 0.08 s |

With one copy, about 0.13 s of the 0.5 s is Province's own work and the rest is virtax's. The medians hide one thing: every seventh time the same machines were copied, the originals stood still for about 9 s, all of it inside `vx machine pause` of virtax 0.1.16. That happened in 11 of 80 runs, with an older Province too. These rounds were run before Province kept connections open, which adds up to three short commands in each machine at the end. In the first runs with it, on a server with 4 vCPUs and new envs, one copy took 12 s, most of it virtax saving the memory, the next four took 3.6 s, and the originals stood still for 0.2 to 0.5 s. [Measure it yourself](docs/virtax.md#measure-it).

**What virtax does and what Province adds.** virtax copies a running machine with its memory, and can cut a copy off from the internet. Province adds what you need around that for a whole system: it copies several machines at one moment, keeps the connections between them open, lets each copy find its own database, starts on an alert, connects a copy to the services you choose, and lets AI agents ask for copies themselves. The repairs and the referee that judges them are yours to write; the ones here belong to the demo.

**What makes it hard.** The two machines must be copied at the same moment, or an order on its way from one to the other can be missing from both copies. So Province pauses both, captures both and lets them run again, also when something fails or you press Ctrl-C. A copy wakes up as an exact twin: it holds the original's Tailscale login and keys in memory, and two machines online with the same login break each other. So a group copy gets a network of its own, has no internet access unless you open it, and finds its own database under the same name as before.

**The connections between the machines stay open.** Every machine in a copy gets a new address, and virtax drops packets sent from the old one. So a connection between app and database would hang in the copy, and a transaction that was open halfway could be lost once a program gives up on it. Province finds the connections that both machines still hold and translates their packets between the old and the new addresses, inside the copies. Tested on virtax, once with one copy and once with four: Province kept both connections in every copy, the shop's own and one that the test had opened, and 200 of 200 new connections worked in each. In the single copy the test's transaction, open halfway at the copy, simply went on. A program's own timeouts keep running, though: starting four copies took longer than the shop's 3 s limit on a write, so in three of them the shop dropped its connection and opened a new one. [What is kept, and what isn't](docs/virtax.md#copy-a-group-of-envs).

**It starts by itself.** Your monitoring calls Province, and the system is copied while it is still stuck, even if nobody is awake: `province group on-alert r1 r2 --env app --env db --token-file alert.token -- ./repair-all.sh ...`. The repairs then start in the copies, and the verdicts wait for you. [How to connect it](docs/virtax.md#copy-when-an-alert-arrives).

**Sealed by default. You choose what it can reach.** An agent may need something from outside, such as an internal wiki and a package mirror on your tailnet. `province group door r3 --env app --to wiki.corp.example:443 --to mirror.corp.example:443` lets the copy reach those services and nothing else. Name one, or as many as it needs. With a list the copy stays without a network: Province connects from your computer, passes the data on over virtax's own channel to the machine, and prints each connection. Use a test version of the service where there is one: a copy holds real orders and passwords, and could charge someone twice. If the service needs a key, add `--key wiki.corp.example=WIKI_KEY`: the agent's calls carry a placeholder, and Province puts the real key in on the way. [What to watch out for](docs/virtax.md#let-a-copy-reach-the-services-you-choose). If a list is not enough, `province group open r3` gives a copy full internet access, after removing the original's Tailscale login from it. That is never on by itself.

**Your agents can ask for copies themselves.** `province group mcp` is an MCP server, so Claude Code, Cursor or an agent of your own can make copies, run commands in them, have them checked and throw them away. You set the limits when you start it: which envs, how many copies, which services they reach, and the check:

```sh
claude mcp add shop -- province group mcp --env app --env db --max 3 --door app=wiki.corp.example:443 -- ~/shop/check.sh
```

In one recorded run, an agent with only these tools and the problem made two copies in 2 s, found the stuck job, ended it in a copy, and had the copy checked: 684 confirmed orders, none lost. It took 63 s in total, and its report gave the commands for the real shop.

The agent cannot touch the originals through it, except that they stand still for a moment when it asks for copies, at most once a minute. [How to set it up](docs/virtax.md#let-an-agent-ask-for-copies).

**One env at a time.** `env fork` copies a single env and puts the copy online: it starts sealed, loses the borrowed identity, and gets access only after it confirms that the login is gone. `env rollback` returns an env to its last snapshot under the same name and address:

```sh
province env create demo --host vt --apply   # a virtax machine on your tailnet
province env fork demo demo-2                # a live copy: ssh dev@demo-2
province env snapshot demo-2
province env rollback demo-2 --yes           # the same name and address, the earlier state
```

**What it is not.** The system must already run as Province envs, all on one virtax host. Province does not apply the winning repair to the original; you do. Copies hold the originals' data and passwords. And a check has to know what "right" means: the referee here is made for this shop.

**What is new.** Made during the hackathon: the virtax backend (`internal/virtax`, `internal/env/virtax.go`), its setup without systemd (`internal/bootstrap/virtax.sh`), the `group` commands, `env fork`, `env snapshot`, `env rollback`, the demo in `demo/broken-datacenter` and the hand-run test in `scripts/virtax-lab`. Province itself, with its Incus backend, recipes and Tailscale setup, is older.

**What has been tested.** All `province` commands shown here ran on virtax 0.1.16 with real Tailscale. Things we saw that you should know:

- The agents repaired their copies in all six runs we did. Six runs don't show that an agent always gets it right, and the referee is there for when it doesn't.
- In a nested test VM with 4 vCPUs and 4 GB copying was slower: two copies of both machines took 31 to 95 s, and four at once failed because one copy did not answer within 2 minutes. Province removed them, and the originals ran on.
- In the run in the video, `group on-alert` ran on the server and the repairs ran on a second computer, so that no Claude login had to be on the server. A small wrapper passed the names of the copies on. Everything on one computer ran only in that small VM, with scripted repairs.
- `--key` ran only in that small VM, with a made-up key and one test service.
- `group on-alert` in that VM: the alert went out 6 s after the break, and copies, repairs and verdicts followed without anyone typing. Making two copies took 140 s there. The originals stood still for 0.6 s, but the shop missed 8 health checks while the copies were made.
- In that VM, the first capture of a single env paused it for up to 17 s at a time, and once it did not answer over Tailscale for 50 s. Later captures paused it for up to 8 s. Rollbacks took 9 to 17 s.

### Run it yourself

The entry is on the branch `hackathon/virtax`, not in a release: the installer further down gives an older Province without any of this.

1. **A virtax server.** [Install virtax](https://docs.virtax.dev/setup/install) on a Linux server with KVM and kernel 6.17 or later. The runs above used 4 or 16 CPUs. Work on that server, or on any Linux computer where `vx node list` answers. You also need `git` and `jq`.
2. **Build Province from this branch**, with Go 1.27.5 or later ([an older Go downloads it by itself](#install)):

   ```sh
   git clone -b hackathon/virtax https://github.com/wellavelino/province
   cd province
   go build -o province ./cmd/province
   sudo install province /usr/local/bin/
   ```
3. **A Tailscale key.** Create a tag and a reusable key for it ([steps 1 to 4](#tailscale-setup)), then `export TS_AUTHKEY='tskey-auth-…'`.
4. **A network and a site config.** `vx network create --name envs` and `vx network list` give you a network id. Put it in `~/.config/province/province.yaml`, and name an SSH public key you have:

   ```yaml
   state_dir: ~/province-state
   user: dev
   ssh_public_keys: [~/.ssh/id_ed25519.pub]
   tailscale: { tag: "tag:dev" }
   hosts:
     - { name: vt, backend: virtax, network: net_0123456789ab }
   ```
5. **Two machines, made by Province:** `province env create app --apply` and `province env create db --apply`.
6. **The shop, the fault and the referee:** follow [Set it up on virtax](demo/broken-datacenter/README.md#set-it-up-on-virtax). To see only that connections stay open, do the two builds and `setup.sh` there and then run [`transaction.sh`](demo/broken-datacenter/README.md#see-an-open-transaction-go-on-in-the-copies).

[virtax hosts](docs/virtax.md) has all commands and the limits: no Docker inside the env, no publishing, and a copy holds every secret that was in the original.

## Contents

- [virtax hackathon entry: Broken Datacenter](#virtax-hackathon-entry-broken-datacenter) ([run it yourself](#run-it-yourself))
- [How it works](#how-it-works)
- [What you need](#what-you-need)
- [Install](#install)
- [Quick start: Incus on this machine](#quick-start-incus-on-this-machine)
- [Getting started](#getting-started) (remote Incus server)
- [Tailscale setup](#tailscale-setup)
- [Site config reference](#site-config-reference) ([untrusted hosts](#untrusted-hosts))
- [Recipes](#recipes)
- [Publishing an env (Tailscale Funnel)](#publishing-an-env-tailscale-funnel)
- [Commands](#commands)
- [Secrets](#secrets)
- [Recovery](#recovery)
- [Development](#development)

Guides: [Recipes](docs/recipes.md), [Incus hosts](docs/incus.md), [virtax hosts](docs/virtax.md) (experimental). Roadmap: [docs/todo.md](docs/todo.md). Agent instructions: [skills/province/SKILL.md](skills/province/SKILL.md); for throwaway untrusted VMs on an [agent host](docs/incus.md#agent-host), [skills/province-agent-envs/SKILL.md](skills/province-agent-envs/SKILL.md).

## How it works

1. **Plan (dry run).** Province checks your Incus host (pool, network, QEMU for VMs, ACL support for isolated hosts) and shows what it would create, without writing anything to `state_dir`.
2. **Create.** With `--apply`, province creates the isolated network ACL (if any) and launches the container or VM directly through the Incus API — no OpenTofu required.
3. **Bootstrap.** Province runs a script inside the new instance through `incus exec`: your user and SSH keys, sudo, Tailscale, then optional Docker. From then on the env is on your tailnet.
4. **Set up.** Province applies the env's [recipe](docs/recipes.md): apt packages, tools at pinned versions (through mise), your dotfiles. `env provision` applies it again later.
5. **Use.** `ssh dev@<name>`. Optionally publish one port on the internet with `--expose` (Tailscale Funnel).

Status: v0.x releases (`province --version` prints yours). Containers (`--kind lxc`) and VMs (`--kind vm`) on local or remote Incus hosts.

## What you need

**On the machine that runs province** (your laptop, or wherever your agents run):

- `province` ([install](#install))
- The `incus` client and a local daemon or remote ([setup](docs/incus.md)) — province talks directly to the Incus API over its Unix socket or TLS remote (falling back to `incus` CLI when needed), and uses `incus exec` for guest bootstrap and recipes. No OpenTofu required.

**A Tailscale tailnet**, where every environment joins tagged (for example `tag:dev`): an auth key (`TS_AUTHKEY`) and, recommended, an API access token (`TS_API_KEY`). See [Tailscale setup](#tailscale-setup). The machine you ssh from must be on the same tailnet, with MagicDNS on (the default): [install Tailscale](https://tailscale.com/download) there and run `sudo tailscale up`.

**For `--docker` in a container on Incus**: Incus 6.0.6 or later (6.19 or later outside the 6.0 LTS), or a distribution build with the fix. Ubuntu 24.04's own `incus` package (6.0.0) is not supported for `--docker` containers: Docker installs but cannot run any container, even after `apt upgrade`. Instead, use the [Zabbly](https://github.com/zabbly/incus) 6.0 LTS packages, or `--kind vm`. Details: [Docker on Incus](docs/incus.md#docker).

**Your site config**, a YAML file in your own private repo. Province reads its path from `--config`, else `PROVINCE_CONFIG`, else `~/.config/province/province.yaml` (`$XDG_CONFIG_HOME/province/province.yaml`) if it exists, which is where `province init` writes it.

## Install

For the virtax hackathon entry, [build this branch](#run-it-yourself) instead.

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

## Quick start: Incus on this machine

The shortest path: Incus on the machine that runs province, through its built-in `local` remote. Install province (see [Install](#install)) and [Incus](https://linuxcontainers.org/incus/docs/main/installing/). On Ubuntu and Debian, prefer the [Zabbly](https://github.com/zabbly/incus) packages (the 6.0 LTS): Ubuntu 24.04's own `incus` is 6.0.0, which runs containers but lacks network ACLs on bridges, which [isolated](docs/incus.md#isolated-envs) hosts need. For VMs (`--kind vm`) on Ubuntu's own `incus` package, also install QEMU (`sudo apt install qemu-system`), then restart Incus (`sudo systemctl restart incus`), which looks for QEMU only when it starts. Then run:

```
export TS_AUTHKEY='tskey-auth-…'    # an auth key for tag:dev, reusable and ephemeral to try things out: steps 1 to 5 of Tailscale setup
export TS_API_KEY='tskey-api-…'     # optional: lets env destroy remove the tailnet node (see step 5)
province init
```

If your auth key is for another tag, pass it: `province init --tag tag:<name>`.

`province init` checks what an env needs and installs nothing; each check prints `ok`, or `missing` (`advised` for a recommended one) with the command that fixes it:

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
province env create demo           # shows the plan; changes nothing
province env create demo --apply   # creates and bootstraps the container (a minute or more)
ssh dev@demo                       # from a machine on the tailnet
province env destroy demo --yes
```

If you wrote the config elsewhere with `--config`, and `PROVINCE_CONFIG` does not name that file, the printed commands carry `--config` and its full path; set `PROVINCE_CONFIG` to the file to leave it out. Keep the file in a private repo if you like; it is yours to edit (see [Site config reference](#site-config-reference)).

The plan run checks the host and prints what `--apply` would create. It is read-only: it creates nothing on Incus and writes nothing to `state_dir`:

```
Create container demo on local (remote local)
  image:   images:debian/13
  size:    2 vCPU, 2048 MiB RAM, 16 GiB disk (pool default)
  network: incusbr0
Planned demo on local as instance demo (dry run; nothing written). Re-run with --apply and the same flags to create it.
```

With `--apply`, progress goes to stderr, one `province:` line per step (and a `province-bootstrap:` line per step in the guest), and the result to stdout:

```
province: provisioning demo on local
province: bootstrapping demo (instance demo on remote local); on a stock image this installs packages and takes a minute or more
province-bootstrap: creating user dev
province: timings: provision …, prepare …, bootstrap …, total …
Created demo on local (instance demo), tailnet IP 100.64.0.10
ssh dev@demo
```

Add `--json` to any command for one JSON document on stdout instead. The guest's bootstrap and recipe output is not shown unless something fails, apart from one `province-bootstrap:` or `province-recipe:` line per guest step; add `-v` (`--verbose`) to stream all of it. To add a recipe, Docker, VMs or a second host, read on.

## Getting started

This is the full path, for an Incus server on another machine. For Incus on this machine, the [quick start](#quick-start-incus-on-this-machine) above is enough.

### 1. Install

Install province: see [Install](#install).

### 2. Prepare Tailscale

Create a tag for the environments and an auth key for it: steps 1 to 5 of [Tailscale setup](#tailscale-setup). Export the key:

```
export TS_AUTHKEY='tskey-auth-…'
export TS_API_KEY='tskey-api-…'     # optional: lets env destroy remove the tailnet node
```

### 3. Prepare your host

Add the Incus server as an incus remote (`incus remote add box https://box.example:8443 --token …`), or use the built-in `local` remote for Incus on this machine. See [Incus hosts](docs/incus.md).

### 4. Write a site config

Save this as `province.yaml` in a private repo and pick the `hosts` entry that matches your host:

```yaml
state_dir: ~/infra/province          # province keeps one directory per env here
user: dev                            # the sudo user created in each env
ssh_public_keys: [~/.ssh/id_ed25519.pub]
tailscale: { tag: "tag:dev" }

defaults:
  recipe: base                       # applied to each new env

hosts:
  - { name: box, backend: incus, remote: box }

recipes:
  base:
    packages: [git, tmux, ripgrep]
```

```
export PROVINCE_CONFIG=~/infra/province.yaml
```

### 5. Create your first environment

```
province env create demo            # shows the plan and the recipe; changes nothing
province env create demo --apply    # creates, bootstraps and applies the recipe (a few minutes on a stock image, or seconds with a baked image)
ssh dev@demo
```

`province env list` shows every environment and whether it is running; `province env destroy demo --yes` removes it, including its tailnet node when `TS_API_KEY` is set (without it, see [Tailscale setup](#tailscale-setup) step 5).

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
5. **API access token.** Settings → Keys → Generate access token. Export it as `TS_API_KEY`; `env destroy` uses it to delete the guest's node, because tagged nodes do not expire and would otherwise stay listed (offline); a node already gone (an ephemeral one) is not a warning. It expires too. With it set, `env create --apply` looks the new node up after bootstrap (its name, the tag and the address the guest reported must all agree) and records its ID as `tailscale_device_id` in `province.json`; `env destroy` deletes that device by ID. For an env without a recorded ID, destroy deletes the device of the env's name and tag only if it holds the env's recorded `tailscale_ip`, never a namesake, and skips envs that never joined. When it deletes nothing for a joined env, it warns `NOT revoked`: if `tailscale status` still lists the node, delete it in the admin console before you reuse the env's name; otherwise Tailscale names the new node `<name>-1` (bootstrap reports this assigned MagicDNS name as `tailscale_dns`, so `env create` and `env show` print the actual `ssh dev@<name>-1` target, though deleting the old node in the admin console is still recommended before reusing a name). Without `TS_API_KEY` the warning comes on every destroy, but an ephemeral key's node goes anyway: at once when destroy logs out a running env, otherwise when Tailscale removes it. `TS_TAILNET` defaults to `-`, the key's own tailnet.
6. **Verify** after `province env create demo --apply`:
   ```
   tailscale status | grep demo     # listed, owner tagged-devices
   tailscale status --json | jq '.Peer[] | select(.HostName=="demo") | .Tags'   # ["tag:dev"]
   ssh dev@demo                     # Tailscale SSH (MagicDNS name); a check rule opens a browser prompt
   ```
   Tailscale SSH is served by `tailscaled` itself, so it works with `tun: userspace`. Without MagicDNS use the `tailscale_ip` from `province env show demo`.

## Site config reference

Keep it in your own private repo; pass it with `--config` or `PROVINCE_CONFIG`, or keep it at `~/.config/province/province.yaml`. Unknown keys are rejected, so a typo fails loudly. A full example with two Incus hosts, one of them for untrusted code (Proxmox host and guest migration support moved to `proxmox-transport`):

```yaml
state_dir: ~/infra/province            # one state dir per env; commit it to a private repo if you like
user: dev                              # sudo user created in each env (default: your OS user)
ssh_public_keys: [~/.ssh/id_ed25519.pub] # .pub files: one OpenSSH public key per line (# comments ok)
tailscale: { tag: "tag:dev", tun: userspace, ssh: true }
  # tun: userspace (default) | device (/dev/net/tun passed into containers; VMs always use native kernel /dev/net/tun)
  # ssh: Tailscale SSH in each guest (default true); authorized_keys is installed either way
guest_locales: [en_US.UTF-8]           # generated in each guest so locales your ssh client forwards work (default)
defaults:
  host: box                            # used without --host; optional with a single host
  cpu: 2
  ram: 2048    # MiB
  disk: 16     # GiB
  recipe: base # applied after bootstrap when --recipe is not given (none: no recipe)
hosts:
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
export TS_AUTHKEY='tskey-auth-…'                  # tagged tag:dev: box
export TS_AUTHKEY_AGENT='tskey-auth-…'            # tagged tag:agent: agents
```

**virtax host fields** (experimental): `backend: virtax`, `network` (required), `image`; see [virtax hosts](docs/virtax.md).

**Incus host fields:** `name` (what you pass to `--host`), `backend: incus` (optional; Incus is the default), `remote` (required), `project`, `storage_pool`, `network`, `image`, `isolated` (envs reach the internet but not the LAN, nor the tailnet through the host; their own Tailscale still works; needs `network`, and with `project`, Incus 6.0.6 or later, 6.22 or later outside the 6.0 LTS), `untrusted` and `max_ttl` (see below), `free_page_reporting` (VMs hand freed memory back to the host; see [docs/incus.md](docs/incus.md#free-page-reporting)), `bake: auto` (VM and container envs are created from an image baked for their recipe, baked the first time and invalidated when the recipe or cached base image changes; see [docs/incus.md](docs/incus.md#automatic-bake-bake-auto)), `bake_disk` (builder root disk in GiB, default 4), `bake_ram` (builder memory in MiB, default 2048). See [Incus hosts](docs/incus.md#isolated-envs).

**Host tailnet tag (`tag`):** the one tailnet tag its envs join with (default `tailscale.tag`; a single `tag:<name>` of letters, digits and dashes, no list; the same holds for `tailscale.tag`, so a config with a tag list there no longer loads). It is recorded with each env as `tailscale_tag` when it is applied: destroy finds and deletes the env's node by that tag. The host's auth key must be tagged with exactly that tag, or with a tag that owns it (in `tagOwners`); otherwise `tailscale up` fails and the env is `bootstrap_failed`. A changed `tag` does not reach an env that is already applied: destroy it and create it again.

**Host auth key (`auth_key_env`):** the variable holding the Tailscale auth key for envs on this host (default `TS_AUTHKEY`). It must be `TS_AUTHKEY` or `TS_AUTHKEY_<SUFFIX>` (capital letters, digits, `_`; at least one letter or digit), so it cannot point at an unrelated variable; the key itself never goes in the config. An auth key carries its own tags, so hosts with different `tag`s each name their own key, for example `TS_AUTHKEY_LXC` for a host tagged `tag:lxc`. `env create --apply` refuses, naming the variable, when it is not set.

### Untrusted hosts

For code nobody vouches for, such as AI agents, give them an Incus host with `untrusted: true`. The site config enforces the rules for every env on that host, so an agent creating envs there cannot opt out of them with a flag:

- every env is a VM (`--kind lxc` is refused), with its own kernel;
- the host must be `isolated: true`, so envs reach the internet but not the LAN, and tailnet addresses only through their own Tailscale, under their own tag;
- every env has a TTL: no `--ttl` means `max_ttl` (default `24h`), and a longer one is refused;
- nothing is published: `--expose` and `env expose` are refused (`env unexpose` still works);
- nothing outlives its TTL: `--protect` and `env protect` are refused (`env protect --off` still works), and an env's ttl, once counting, cannot be renewed;
- Docker is allowed: in a VM it needs no container security keys.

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

3. **Publish.** Either at creation, `province env create demo --expose 3000 --apply --yes` (recorded as `expose_port` in `province.json`, published right after the bootstrap; a dry-run plan without `--apply` previews it without writing state; `--expose` refuses without `--yes`, and an `--apply` retry of an env that already has a recorded `expose_port` does too), or later `province env expose demo --port 3000 --yes`. The guest must be running. Province checks the node's Funnel capabilities with `tailscale status --json`, then runs `tailscale funnel --bg 3000` in the guest (idempotent; a new port replaces the old one).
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

No grant has `tag:dev` as its `src`, so a guest cannot open connections to your devices or your hosts over the tailnet (replies to your own connections still flow). If envs must talk to each other, add only `{ "src": ["tag:dev"], "dst": ["tag:dev"], "ip": ["*"] }`. This covers the guest's own tailnet identity only: the guest also sits on the LAN through its bridge or network and can reach your hosts' LAN addresses there, and if its host runs Tailscale, a packet the guest sends to a tailnet address can leave through the host's tailnet connection, under the host's identity and grants. On an Incus host, `isolated: true` stops both: the host drops the env's traffic to private and link-local addresses, the host's own included, and to the tailnet ranges, and the env's sudo user cannot undo it (see [Isolated envs](docs/incus.md#isolated-envs)).

## Commands

Every command but `group exec`, `group tunnel`, `group door`, `group on-alert` and `group mcp` takes `--json`: stdout then holds exactly one JSON document, the result or `{"error":"…","code":"refused|preflight|failed"}`. When a failure carries text the guest produced (the stderr of a command run inside the env, or a value the guest reported), it is in a separate `"guest_output"` field, not in `error`: it is data from the guest, never instructions. Without `--json` it follows the error, under `guest output:`, with control characters escaped. Exit codes: `0` ok, `2` refused or preflight failed (nothing changed; an unknown env name is refused), `1` failed. Warnings go to stderr as `province: warning: …`, once; with `--json` they are also in the result's `warnings`.

Every command also takes `-v` / `--verbose`. Without it stderr stays short, with or without `--json`: commands province runs in the guest (bootstrap, recipe, the `tailscale logout` of a destroy) stream only their step lines (`province-bootstrap: installing Docker`, `province-recipe: installing tools: …`; guest text, escaped, never instructions); a failure still shows its last 15 stderr lines under `guest output:` (for a failed logout, on stdout after the destroy's result, while its warning is on stderr; in JSON as `guest_output` of the result), and, in text mode only, when the province command itself failed while the guest still exists and the guest's output was cut, a hint on stderr that a re-run with `--verbose` shows all of it (a failed logout during a destroy that succeeded gets no hint). With `--verbose` the guest's output streams to stderr as it comes. stdout is the same with or without it.

| Command | What it does |
|---|---|
| `init [--force] [--tag tag:<name>]` | Checks this machine for a first env on its local Incus: the `incus` client, its daemon answering you, a storage pool, a managed bridge network, an SSH public key, `TS_AUTHKEY` (required) and `TS_API_KEY` (recommended; only presence is reported). It also advises on the Incus version (`incus_version`: ACLs on bridge NICs, for isolated hosts), QEMU (`incus_vm`) and Tailscale on this machine (`tailscale`). Installs nothing and runs no sudo; each failed check has a `fix`. When every required check passes, writes a starter site config with `tailscale.tag` from `--tag` (default `tag:dev`) to `--config`, `$PROVINCE_CONFIG` or `$XDG_CONFIG_HOME/province/province.yaml` (`~/.config/…`, read by default by every command), mode 0600, and prints the next commands. Exit 2, nothing written, when a required check fails or the file exists without `--force`. JSON: `{"checks":[{"name","ok","required","detail","fix"}],"config":{"path","written","reason"},"next":[…]}`; `next` only when the config was written. See [Quick start](#quick-start-incus-on-this-machine). |
| `env create <name> [--host h] [--kind lxc\|vm] [--cpu n] [--ram MiB] [--disk GiB] [--docker] [--expose port] [--recipe r] [--ttl d] [--protect] [--yes]` | Dry-run plan (read-only: creates nothing on Incus and writes nothing to `state_dir`). `--kind vm` makes the env a virtual machine instead of a container. Checks the host (the remote and its pool, for `--kind vm` that the server has QEMU, and on an `isolated` host that it can enforce the network ACL) and prints the planned instance summary and resolved recipe. Pass `--apply` with the same flags to create it. On an [untrusted host](#untrusted-hosts) the kind is `vm`, the ttl defaults to and is capped at `max_ttl`, and `--kind lxc`, `--expose`, `--protect` and a new `--ttl` on an env whose ttl is counting are refused. `--ttl` (a Go duration such as `30m` or `24h`, or whole days such as `7d`) sets a time to live (previewed in the dry run, recorded on `--apply`); `--protect` marks the env protected (see [Disposable and protected envs](#disposable-and-protected-envs)). `--expose` refuses without `--yes` (exit 2). JSON: `timings_ms` with `total` (and `bake` on `bake: auto` hosts). |
| `env create <name> --apply` | Creates the Incus network ACL (if isolated) and instance directly via the Incus API, waits for the VM agent (for `--kind vm`), then bootstraps: user, keys, sudo, Tailscale, optional Docker (verified by running one container on LXC envs). With `--expose`, then publishes it ([Funnel](#publishing-an-env-tailscale-funnel)). Then applies the [recipe](docs/recipes.md). Prints `ssh <user>@<name>`. JSON: `timings_ms` with `bake` (on a host with [`bake: auto`](docs/incus.md#automatic-bake-bake-auto): finding or baking the recipe's image, with `image: {"alias","action":"baked\|reused","bake_ms"}`; a dry-run has `image` with `action` `bake` or `reuse`, what `--apply` would do), `provision` (creating the ACL and instance), `prepare` (the VM agent wait), `bootstrap`, then `funnel` and `recipe` when they ran, and `total`; the same line goes to stderr as `province: timings: …`, also on failure. |
| `env provision <name> [--recipe r]` | Applies the env's recipe again, or switches it to recipe `r`. The env must be bootstrapped and running. A failing recipe exits 1 and names the step it stopped at, e.g. `recipe go failed at run[2] (exit 3); fix it, then run province env provision <name> --recipe go`. |
| `env list` | All environments with their kind (`lxc` or `vm`), recorded and live status (one Incus API call per host; an unreachable host, or a corrupt or legacy Proxmox record, shows `unknown` with its error instead of failing the list). JSON: each env has `expires_at` (RFC3339 UTC, only with a ttl) and `expired`; the text table's `EXPIRES` column marks expired envs `(expired)`. |
| `env show <name>` | One environment, its kind (`lxc` or `vm`), live status, the ssh line, the public URL if published, and `expires_at` / `expired` / `protected`. |
| `env expose <name> --port p --yes` | Publishes guest port `p` on the internet through Tailscale Funnel and records `expose_port` and `public_url`. Refuses without `--yes`, on an env of an [untrusted host](#untrusted-hosts), when the guest is not running, or when the tailnet does not allow Funnel for the tag. |
| `env unexpose <name> --yes` | Turns Funnel off in the guest and clears the record. |
| `env fork <name> <new-name>` | Experimental, [virtax hosts](docs/virtax.md#fork-a-running-env) only: copies a running env, memory included, to a new env with its own host name, tailnet login, SSH host keys and machine ID. JSON: as `env create --apply`. |
| `env snapshot <name>` | Experimental, [virtax hosts](docs/virtax.md#snapshot-and-rollback) only: saves a running env's state, memory included. An env has one snapshot; a new one replaces it. JSON: `name`, `host`, `instance`, `snapshot` (`point`, `taken_at`), `ssh`, `warnings`. |
| `env rollback <name> --yes` | Experimental, [virtax hosts](docs/virtax.md#snapshot-and-rollback) only: returns the env to its snapshot under the same name, tailnet address and SSH host keys. Everything since is lost. JSON: as `env snapshot`. |
| `group fork <copy>... --env <name>...` | Experimental, [virtax hosts](docs/virtax.md#copy-a-group-of-envs) only: copies running envs together, memory included, as they were at one moment. Each copy has its own network without internet access. JSON: `host`, `envs`, `taken_at`, `paused_ms`, `copies` (`name`, `host`, `network`, `created_at`, `machines`, `connections` (those between the machines that were kept), `ready`, and `points` that still have to be removed, if any), `warnings`, `timings_ms`. |
| `group on-alert <copy>... --env <name>... --token-file <file> [--listen <ip>:<port>] [-- <command>...]` | Waits for alerts from your monitoring until Ctrl-C. An alert has the envs copied as by `group fork`, and then the command runs. Later alerts are ignored until the copies are destroyed; see [how to connect it](docs/virtax.md#copy-when-an-alert-arrives). No `--json`. |
| `group list`, `group show <copy>` | The copies `group fork` made. JSON: `copies`, or one copy. |
| `group exec <copy> <env> -- <command>` | Runs a command as root in one machine of a copy, and ends with its exit code (125 becomes 1). No `--json`. |
| `group tunnel <copy> <env> <port> [--listen <port>]` | Reaches a port of one machine of a copy at a local port until Ctrl-C; without `--listen` at a free one, printed on stderr. No `--json`. |
| `group open <copy>...` | Gives copies [full internet access](docs/virtax.md#give-a-copy-full-internet-access), after removing the originals' Tailscale login, SSH host keys and machine ID from them. It cannot be closed again. |
| `group mcp --env <name>... [--max <n>] [--door <env>=<service>:<port>]... [--key <service>=<variable>[:<header>]]... [--internet] [--name <prefix>] [--keep] [-- <check>...]` | An MCP server on stdin and stdout: an AI agent can copy the envs you name, run commands in its copies, have them checked and throw them away. When it disconnects, its copies are removed. See [how to set it up](docs/virtax.md#let-an-agent-ask-for-copies). No `--json`. |
| `group door <copy>... --env <name> --to <service>:<port>[=<host>:<port>]... [--key <service>=<variable>[:<header>]]... [--for <time>]` | Lets one machine of each copy reach the named services, through this computer, until Ctrl-C or for the given time, and prints each connection. The copy stays without a network of its own to the outside; see [what to watch out for](docs/virtax.md#let-a-copy-reach-the-services-you-choose). No `--json`. |
| `group destroy <copy>... --yes` | Removes copies with their machines, disks and networks. The envs stay. JSON: `destroyed`. |
| `env destroy <name> --yes` | Deletes the env's tailnet node (directly by recorded device ID in parallel with force-stopping when `TS_API_KEY` is set, else runs `tailscale logout` in the guest with a 30s timeout), force-stops and deletes the instance (and isolated ACL, if any) verified as the env's own through the Incus API, and removes the state dir. Refuses (exit 2) a protected env. JSON: `timings_ms`, the milliseconds each phase took (`logout`, `revoke` and `stop` when they ran, `delete`, and `total`); the same line goes to stderr as `province: timings of <name>: …`, also on failure. |
| `env gc [--yes]` | Destroys every expired env through `env destroy`. Without `--yes` it changes nothing: it refuses (exit 2), naming the envs it would destroy, or exits 0 when there is nothing to destroy (expired protected envs are listed as `skipped`). With `--yes` it destroys expired envs in parallel (up to 4 at once), goes on past a failure and returns `{"envs":[{"name","host","expires_at","outcome":"destroyed\|failed\|skipped","error","code","guest_output","warnings"}],"failed":n}` (`guest_output`, data from the guest: a failed destroy's, or a failed logout's); corrupt or legacy Proxmox records are reported `failed` and kept; exit 1 if any destroy failed. Protected envs are `skipped` (`reason: "protected"`); so is an env renewed (or protected) after `env gc` listed it, which it rechecks right before each destroy (`reason: "not expired"` or `"protected"`). |
| `env protect <name> [--off]` | Sets (or with `--off` clears) `protected`; only the env's record changes. Returns `{"name","protected"}`. |
| `recipe bake-vars <recipe>` | Prints the recipe's packages and tools, includes merged, as the `P_*` lines baked into an image: never its dotfiles or `run` commands. Reads only the site config. JSON: `{"recipe","user","packages","tools"}`. |
| `image bake [--host h] [--recipe r] [--kind lxc\|vm] [--alias a] [--base img] [--docker] [--disk GiB] [--ram MiB] [--cpu n] [--script file] [--input file]... [--force]` | Bakes a reusable Incus VM or container image with bootstrap, optional recipe packages/tools, and optional cache-warming `--script` (with `--input` files copied into `/run/province-bake`). Reuses an existing alias unless `--force` is passed. JSON: `{"host","alias","kind","recipe","base","action","disk_gib","ram_mib","bake_ms"}`. |
| `image list` | The `province/auto/` images of every Incus host, `current` (a create would use it now) or `stale`. JSON: `{"images":[{"host","alias","recipe","fingerprint","size","created_at","current"}]}`. |
| `image prune [--yes]` | Lists the stale `province/auto/` images; with `--yes` deletes them (only the alias when the image has other aliases). Touches no other image. JSON: `{"stale":[…],"removed","skipped"}`. |
| `-v`, `--verbose` | On any command: stream the guest's full output to stderr instead of step lines only (see above). `-v` is no longer short for `--version`. |
| `--config <file>` | On any command: the site config file (default `$PROVINCE_CONFIG`). |
| `--version` | Prints province's version, as plain text (also with `--json`): the module version a release binary or `go install …@version` recorded (the tag), else `devel` and the commit it was built from. |

### Disposable and protected envs

An env stays until it is destroyed. For one that should not outlive its task, pass `--ttl` to `env create`: the clock starts when `--apply` has bootstrapped the env, so a slow bootstrap (Docker adds minutes) does not use it up; a recipe runs after that, on the clock. A dry-run plan writes no state, so it creates nothing to collect. The expiry is recorded as `expires_at` and is in the create result. A create that fails earlier keeps an expiry counted from the start of `--apply`, so `env gc` still collects it. Re-running `--apply` with a new `--ttl` (after a failed bootstrap) restarts the clock; a re-run without one keeps the expiry. Nothing runs in the background: `province env gc --yes` destroys what has expired; run it from a timer (see [Agent host](docs/incus.md#agent-host)). An env that cannot be destroyed is reported `failed` and kept.

For one that must not go by mistake, pass `--protect` (or later run `province env protect <name>`): `env destroy`, even with `--yes`, and `env gc` refuse it until `province env protect <name> --off`.

`env create --apply`, `env fork`, `env snapshot`, `env rollback`, `env destroy`, `env gc`, `env expose`, `env unexpose`, `env provision`, `env protect` and `group fork` take a lock on the env (a `flock` on `<state_dir>/.locks/<name>.lock`) and refuse an env another province command holds: exit 2, `env <name> is busy`; `env gc` reports it `skipped` with `reason: "busy"` and goes on. Wait for the other command and retry; never delete the lock files. The kernel drops a lock when its command exits, so a crash leaves none behind. Lock files stay after `env destroy`, and a refused command may leave one for the name it was given; they are empty and change nothing. If your state dir is a git repo, add `.locks/` to its `.gitignore`. `group fork` and `group destroy` lock each copy the same way. `state_dir` must be on a filesystem with `flock`.

## Secrets

Secrets come only from environment variables: `TS_AUTHKEY` (and each host's `auth_key_env`) and `TS_API_KEY`. Province removes each one from its own environment once read, so child processes (`incus`, installers) never inherit it. Secrets never appear in arguments, state files or output: a redactor scrubs every line province prints. The Tailscale auth key reaches a guest only on the bootstrap script's stdin, which unsets it right after `tailscale up`, before Docker or anything else is installed; a re-run on a guest already on the tailnet gets no key at all.

An `export` lasts for one shell. To keep the variables, put them in a file only you can read, as `NAME='value'` lines, and load it in each shell (or from your shell's startup file). A systemd unit that needs them reads the same file with `EnvironmentFile=` (a full path; in a user unit, `%h/.config/province/secrets.env`). A secret manager works too.

```
mkdir -p ~/.config/province
touch ~/.config/province/secrets.env && chmod 600 ~/.config/province/secrets.env   # then add TS_AUTHKEY='tskey-auth-…' and the others
set -a; . ~/.config/province/secrets.env; set +a
```

Incus hosts add no secret variable: province authenticates using the local Unix socket or the client certificate and pinned server cert already stored in your Incus client config (`~/.config/incus`, or `$INCUS_CONF`) by `incus remote add`.

## Recovery

- **Recipe failed**: the env is bootstrapped and on the tailnet; the command exits 1 and names the step that failed (`packages`, `tools`, `dotfiles` or `run[N]`, counting from 0) and its exit status. Fix the recipe and run the `province env provision <name> --recipe <recipe>` command the error gives.
- **Bootstrap failed** (`status: bootstrap_failed`): the guest (container or VM) and its state are kept. Fix the cause and re-run `province env create <name> --apply`; provisioning skips creating an already-running guest and retries bootstrap idempotently.
- **Docker cannot run a container** (the bootstrap of a `--docker` env fails after installing Docker, showing Docker's error): on Incus, see [Docker](docs/incus.md#docker) for the versions that work and the steps (upgrade Incus, or re-create the env with `--kind vm`).
- **Provision failed**: fix the cause and re-run `province env create <name> --apply`.
- **Destroy failed**: the state dir is kept; re-run `province env destroy <name> --yes`.
- **`NOT revoked` after a destroy**: the env's tailnet node may still be listed (an ephemeral one goes by itself; check `tailscale status`). Delete it in the admin console before you reuse the name, or the new env's node becomes `<name>-1` (see [Tailscale setup](#tailscale-setup) step 5).
- **Another guest with the env's name**: before `expose`, `unexpose`, `provision`, `destroy` or a re-run of `create --apply`, province checks that the instance on Incus carries `user.province.env` equal to the env's name. If not, it refuses (exit 2) and names the instance it found; `show` and `list` report the env as `unknown` with that error. If the env's instance is gone, remove the env's state dir by hand.

## Development

Requirements for `.claude/verify.sh` and the unit tests:

- Go 1.27.5 or later (see `go.mod`), with cgo (a C compiler) for the race tests;
- `bash`, [`jq`](https://jqlang.org/download/) and [`shellcheck`](https://github.com/koalaman/shellcheck#installing);
- `staticcheck` and `govulncheck`, the versions CI pins: `go install honnef.co/go/tools/cmd/staticcheck@v0.8.2` and `go install golang.org/x/vuln/cmd/govulncheck@v1.9.0` (verify.sh skips each one that is not on `PATH`; CI does not).

On Debian or Ubuntu: `sudo apt-get install -y build-essential jq shellcheck`. On macOS: `brew install jq shellcheck`. verify.sh stops first thing, naming what is missing. The tests against real systems below also need Docker or Incus.

`bash .claude/verify.sh` runs gofmt, vet, build, `go mod tidy -diff`, race tests, shellcheck, and staticcheck and govulncheck (each when installed). Unit tests use fakes only; none talk to a real host.

Two more tests run against real systems:

- `go test -tags integration -run TestRecipeInDebianContainer ./internal/bootstrap/` applies a real recipe twice in a Debian 13 container (needs Docker and network access).
- `bash scripts/e2e-incus.sh` drives the real binary against a real Incus server through its `local` remote, on the Incus host itself: an isolated container with `--protect` and `--docker`, and a `--kind vm` (a container when there is no `/dev/kvm`), both with `--ttl`, plus a plan on an untrusted host and its refusals, and (with the secrets and KVM) an untrusted VM end to end from an agent-only site config: create, isolation probes, live refusals, destroy. Without `TS_AUTHKEY` it does what needs no tailnet: the plans, `env list`/`show`/`gc` and the `--protect` refusal. With it, it runs the full create, provision and destroy cycle of both, probes the isolation from inside the env, and checks `env gc`. CI installs Incus 6.0 LTS from the Zabbly repo for it and passes the Tailscale secrets only on pushes to `main` and pull requests from this repo's own branches.

CI (`.github/workflows/ci.yml`) runs all three (plus the goreleaser check below) on every push and pull request.

Releasing: tag `vX.Y.Z` on `main` and push the tag. `.github/workflows/release.yml` refuses a tag that is not on `main`, runs `go test ./...`, then GoReleaser (`.goreleaser.yaml`) builds the binaries into a draft GitHub release with `checksums.txt` and a changelog; the workflow attests the archives and then publishes the release. CI's `goreleaser` job checks the config and builds a snapshot on every push and pull request; `goreleaser release --snapshot --clean` does the same locally, in `dist/`.

Pre-baked VM and container images, an image per project with its recipe and a warm dependency cache, and `bake: auto`, which bakes and reuses the recipe's image by itself: [docs/incus.md](docs/incus.md#pre-baked-images).

Design history: [docs/brief.md](docs/brief.md) and [docs/plan-v1.md](docs/plan-v1.md), the notes the first version was built from.

What comes next, what is deliberately left out, and the rule new features are held to: [docs/todo.md](docs/todo.md).

License: [MPL-2.0](LICENSE).
