# Incus hosts

Province runs environments on [Incus](https://linuxcontainers.org/incus/). Incus runs LXC containers and QEMU VMs on any Linux machine, so a spare box or your own workstation is enough. (Proxmox VE hosts and `guest move`/`prune` moved to the separate tool `proxmox-transport`.)

On an Incus host, an env is one Incus container, or with `--kind vm` one Incus virtual machine. Province creates it through the Incus API (the local Unix socket, or the remote's HTTPS address with the client certificate from `incus remote add`; the `incus` CLI when neither is available), and runs the bootstrap and recipes through `incus exec`. Inside the guest: your user and SSH keys, sudo, optional Docker, Tailscale, [recipes](recipes.md) and Funnel.

## What you need

- **The `incus` client** on the machine that runs province.
- **An Incus remote** for each Incus host, added once with `incus remote add`. Province and the `incus` client both authenticate through it, so no Incus secret passes through province.
- A storage pool on the server (`default` unless you set `storage_pool`), and a profile or network that gives containers a NIC with internet access.

## Set up the remote

On the Incus server, once:

```
incus config set core.https_address :8443
incus config trust add province          # prints a one-time trust token
```

On the machine that runs province:

```
incus remote add box https://box.example:8443 --token <token>
incus list box:                          # check that it answers
```

This stores a client certificate in your Incus client config (`~/.config/incus`). Treat that directory like an SSH key.

If the Incus server is on your tailnet, use its MagicDNS name in the address (`https://box:8443`) so province works from anywhere you are, not just the LAN.

For Incus on the same machine as province, skip this: use the built-in `local` remote (your user needs to be in the `incus-admin` group).

## Site config

```yaml
hosts:
  - name: box
    backend: incus
    remote: box                 # the name from `incus remote add`
    project: default            # optional: an Incus project to keep envs in
    storage_pool: default       # optional, default "default": the root disk's pool
    network: incusbr0           # optional: attach eth0 to this network instead of the profile's NIC
    image: images:debian/13     # optional, default images:debian/13
    isolated: true              # optional: no LAN access for envs here (needs network); see below
    deny: [203.0.113.7]         # isolated hosts, optional: more IPs or CIDRs envs may not reach, e.g. the router's public IP
    untrusted: true             # optional: VMs only, ttl capped, never published (needs isolated); see below
    tag: "tag:agent"            # optional: the tailnet tag of envs here (default tailscale.tag)
    auth_key_env: TS_AUTHKEY_AGENT # optional: env var holding the host's Tailscale auth key (default TS_AUTHKEY)
    max_ttl: 24h                # untrusted hosts: default and longest --ttl (default 24h)
    free_page_reporting: true   # optional: VMs hand memory the guest frees back to the host; see below
    bake: auto                  # optional: auto-bake and reuse an image per recipe
    bake_disk: 4                # optional, default 4: builder root disk size in GiB
    bake_ram: 2048              # optional, default 2048: builder memory limit in MiB
```

`backend` is optional: every host is an Incus host. A site file from before the Proxmox split, with `backend: proxmox` or Proxmox settings (`node`, `endpoint`, `ssh`, `token_env`, `dump_dir`, `vmid_start`, `defaults.storage`, `defaults.bridge`, `defaults.template`), is refused with each setting named; move those hosts to a `proxmox-transport` config. `defaults.cpu`, `ram`, `disk` and `recipe` apply to every host.

## Use it

With the remote added and the host in your site config, follow the rest of [Getting started](../README.md#getting-started) (Tailscale, then `env create`):

```
province env create api --host box --recipe go
province env create api --host box --recipe go --apply
province env list
```

Before it creates anything, province checks that the remote answers and has the storage pool (and the network, if set). The env's guest is named after the env; `env show` lists it as `instance`.

| Command | On Incus |
|---|---|
| `env create`, `list`, `show`, `destroy` | Yes |
| `env provision` (recipes) | Yes |
| `env expose`, `unexpose` (Funnel) | Yes |
| `--docker` | Yes: sets `security.nesting` and the `mknod` and `setxattr` syscall interception on the instance. See [Docker](#docker) for the Incus versions it needs |
| `tailscale.tun: device` | Containers: passes `/dev/net/tun` through as a `unix-char` device. VMs: always use native kernel `/dev/net/tun` (regardless of `tailscale.tun`) |
| `--kind vm` | Yes: see [VMs](#vms) |
| `isolated: true` | Yes: a network ACL on eth0 (see [Isolated envs](#isolated-envs)) |
| `untrusted: true` | Yes: see [Untrusted hosts](#untrusted-hosts) |

A guest that is stopped can be started with `incus start <remote>:<name>`; commands that need a running guest say so.

## Docker

`--docker` in a container needs Incus 6.0.6 or later (6.19 or later outside the 6.0 LTS), or a distribution build with the fix. Ubuntu 24.04's own `incus` package (6.0.0) is not supported for `--docker` containers: Docker installs but cannot run any container, even after `apt upgrade`. Instead, use the [Zabbly](https://github.com/zabbly/incus) 6.0 LTS packages, or make the env a VM (`--kind vm`), which works on 6.0.0.

With `--docker`, on a container env (`--kind lxc`), the bootstrap ends by running one container: Docker's own `docker-init` (`/usr/libexec/docker/docker-init`), imported as a one-file image, so it needs no registry. If that container cannot start, the bootstrap fails (`status: bootstrap_failed`) and shows Docker's error. A guest whose Docker has no `docker-init` there skips the check (the `--verbose` output says so). VMs skip this check because a VM has its own kernel and cannot hit the container AppArmor bug.

In a container env, Ubuntu 24.04's own `incus` package, 6.0.0, fails this check. Its AppArmor profile for nested containers stops runc with `open sysctl net.ipv4.ip_unprivileged_port_start file: reopen fd 8: permission denied` ([lxc/incus#2623](https://github.com/lxc/incus/issues/2623)). Incus 6.0.6 or later in the 6.0 LTS series, and 6.19 or later otherwise, have the fix, and so do some distribution builds of older versions (Debian 13's 6.0.4, for one). The [Zabbly](https://github.com/zabbly/incus) packages are recent. To recover, either upgrade:

1. Upgrade Incus on the host.
2. Stop and start the env's container, so it gets the new profile: `incus stop <remote>:<name>`, then `incus start <remote>:<name>`.
3. Re-run `province env create <name> --apply`.

Or destroy the env (`province env destroy <name> --yes`) and create it again with `--kind vm`. A VM has its own kernel, so the host's AppArmor profile for containers does not apply; Docker in a VM works on Ubuntu's 6.0.0.

## VMs

`province env create api --host box --kind vm` makes the env an Incus virtual machine (`type = "virtual-machine"`) from the same image alias; Incus picks the image's VM variant. A VM has its own kernel, so it is a stronger wall than a container: use it for untrusted code. It boots in 10 to 30 seconds; before the bootstrap, province waits (up to two minutes) until `incus exec` reaches the VM's agent. Under nested virtualisation (Incus in a VM, itself in a VM) a boot can take several minutes, and the wait can run out: the VM is kept, so re-run `province env create <name> --apply` (see [Recovery](../README.md#recovery)). A pre-baked image ([`bake: auto`](#automatic-bake-bake-auto)) shortens the bootstrap that follows.

- The server needs KVM (`/dev/kvm`) and QEMU; in a Proxmox VM, give it CPU type `host`. Incus's own install page lists QEMU separately: on Ubuntu's own `incus`, run `sudo apt install qemu-system`, then `sudo systemctl restart incus`, since Incus looks for QEMU only when it starts. `incus info` then shows `qemu` under `driver`. Without it, `env create --kind vm` refuses at the plan (exit 2) and says so.
- `--cpu`, `--ram` and `--disk` work as for containers; the root disk is created at `--disk` GiB.
- `--docker` installs Docker as usual; a VM needs none of the container `security.*` keys, so none are set.
- VMs have their own kernel and always use native kernel `/dev/net/tun` (no host device passthrough is needed, even when `tailscale.tun` is `userspace`).
- The kind is recorded with the env: a re-run of `env create` keeps it, and a different `--kind` is refused until the env is destroyed. Records from before kinds existed are containers.

## Isolated envs

With `isolated: true` on a host, its envs reach the internet but not the LAN they sit on, the Incus host included, and they cannot send packets to tailnet addresses through the host: they reach tailnet addresses only through their own Tailscale. Province creates a network ACL, `province-<env>`, and attaches it to the env's eth0 NIC. The host enforces it in its own firewall, outside the container, so the env's sudo user cannot undo it.

What the env may send (egress; the NIC drops everything else):

- anything outside the LAN (`10.0.0.0/8`, `172.16.0.0/12`, `192.168.0.0/16`, `169.254.0.0/16`, `fc00::/7`, `fe80::/10`), tailnet ranges (`100.64.0.0/10`, `fd7a:115c:a1e0::/48`), non-routable/special ranges (`0.0.0.0/8`, `127.0.0.0/8`, `224.0.0.0/4`, `240.0.0.0/4`, `::/128`, `::1/128`, `::ffff:0:0/96`), the Incus host's own global/public IP(s) read from `/1.0/resources`, and the host's `deny` list (below): the internet. If the host's addresses cannot be read, preflight fails closed instead of creating an incomplete ACL. IPv6 link-local is closed because the Incus host answers on its own `fe80::` address on the bridge. IPv6 multicast (`ff00::/8`) stays open for router solicitations and DHCPv6 (IPv4 multicast `224.0.0.0/4` is blocked), and Incus itself accepts neighbour solicitations and advertisements on the NIC before any ACL rule, so IPv6 neighbour discovery still works;
- DNS (UDP and TCP 53) and DHCP (UDP 67 and 547) to the network's own addresses, its `ipv4.address` and `ipv6.address`, which province reads before it creates the env, plus DHCPv4 broadcast discovery (`255.255.255.255` UDP 67).

Incus applies drop rules before allow rules whatever their order, so the ACL is an allowlist with a default drop rather than a drop list with exceptions. The env also gets no profile (an empty `profiles` list): a NIC that the project's default profile adds, such as an `eth1` on the LAN, would not carry the ACL. Its root disk and eth0 are set on the instance itself, so it needs none, but anything else the default profile sets (cloud-init, extra devices) does not reach an isolated env. Default ingress is also `drop` (`security.acls.default.ingress.action=drop`): unsolicited inbound connections to the NIC are dropped, while replies to connections the env opened (including Tailscale's outbound tunnel and Tailscale SSH over it) still flow. The one ingress rule lets DHCPv4 replies in (UDP from the network's own addresses, source port 67, to port 68): a DHCP offer answers a discover sent to `255.255.255.255`, so it is not tracked as a reply, and without the rule the env would never get an address.

`deny` on an isolated host lists more destinations its envs may not reach: IPv4 or IPv6 addresses or CIDRs, such as `deny: [203.0.113.7, 2001:db8:42::/48]`. Use it for your router's public address: a home router usually does hairpin NAT, so an env that connects to the home's own public IP reaches the router and its port forwards, the LAN by the back door, and that address is not on the Incus host, so province cannot find it. On IPv6, LAN devices have global addresses, which the ACL counts as internet: deny the home's delegated prefix and the router's WAN IPv6 address (or its WAN /64) too. The entries are taken out of the internet rule like the host's own addresses; the DNS, DHCP and DHCPv4 reply rules do not change. The site config refuses `deny` on a host without `isolated: true`, and an entry that is not an address or CIDR, has host bits set (`203.0.113.7/24`) or is IPv4-mapped (`::ffff:203.0.113.7`). The list is fixed in each env's ACL when the env is created: after your ISP changes your public address, running envs can reach the new address until they are recreated, so update `deny` and recreate them (see Limits). If your ISP assigns from a stable block, deny the whole block instead. The site config also refuses a list that closes every internet destination, and `env create` checks it again against the host's own addresses before it creates anything.

Before it creates anything, `env create` checks, and refuses with exit 2 otherwise, that:

- the host has `network` set (checked when the site config loads), and it is a managed `bridge` network, such as `incusbr0`, with an IPv4 or IPv6 address;
- the server supports ACLs on bridge NICs (API extension `network_bridge_acl_devices`: Incus 6.0.4 or later in the 6.0 LTS series, 6.4 or later otherwise; Ubuntu 24.04's own `incus` package, 6.0.0, is too old, while the [Zabbly](https://github.com/zabbly/incus) packages are recent);
- the server uses the `nftables` firewall driver, which ACLs on a bridge NIC need (`incus info` shows it under `firewall`). Incus picks `nftables` when the `nft` command is installed and the kernel supports it, unless legacy (non-nft) iptables rules are already in use;
- a host with a `project` other than `default` is on Incus 6.0.6 or later in the 6.0 LTS series, 6.22 or later otherwise. Older servers look the NIC's ACL up in the instance's project instead of the network's ([lxc/incus#2918](https://github.com/lxc/incus/issues/2918)), so the env would fail to start with "Network ACL not found". Upgrade Incus or remove `project:` from the host. The project must keep `features.networks` off (the default): a bridge such as `incusbr0` cannot live in another project, and network ACLs then go in `default`.

Limits:

- The ACL sits on the env's own NIC, so it also covers other instances on the same bridge: their addresses are in a private range too.
- Turning `isolated` on for a host affects envs created after the change. A bootstrapped env keeps the config it was applied with: `env create` refuses it ("already exists"), so destroy it (`env destroy <name> --yes`, after `env protect <name> --off` if it is protected) and create it again. An env that is only planned or failed picks the change up on `env create <name> --apply`. `env show` says whether an env is isolated. A change to `deny` works the same way: the ACL is built from the host's `deny` when the env is created and is not recorded with the env, so a bootstrapped env keeps the list it was created with until it is destroyed and created again.
- The env uses the bridge's DNS server (dnsmasq on the Incus host). A recipe that points DNS at a resolver on the LAN breaks name resolution; a public resolver works.
- The tailnet ranges are closed on eth0. If the Incus host runs Tailscale, a packet the env sends to a tailnet address on eth0 would otherwise be routed by the host into its own tailnet connection and reach the host's peers under the host's identity and grants, whatever the policy says about the env's own tag. The env's own Tailscale does not need eth0 for that: it reaches the coordination server, DERP relays and its peers on their public addresses, and its tailnet traffic goes through its own tunnel, with its own identity and tag. With `tun: userspace` (the default for containers), plain sockets in the guest do not use that tunnel, so a plain connection to a tailnet address is dropped; use `tailscale nc`, or add tailscaled's `--socks5-server` or `--outbound-http-proxy-listen` flag in a recipe (bootstrap rewrites `FLAGS=` in `/etc/default/tailscaled`, so the recipe must set it again on every run and restart tailscaled), to open connections over it. VMs always use native kernel `/dev/net/tun`, so plain outbound tailnet sockets go through the VM's own tunnel and follow its tag policy.
- The ACL closes tailnet addresses, not the host's other uses of Tailscale: if the Incus host uses an exit node, or accepts a subnet route for a public range, the env's internet traffic to those destinations still follows the host's routes, under the host's identity. Do not use an exit node or accept public subnet routes on a host with isolated envs.
- An env created by an older province keeps the ACL it was applied with, which still allows the tailnet ranges: destroy and create it again.
- A NAT64 translator reachable from the env (`64:ff9b::/96`, for example on the router) can reach denied or LAN IPv4 addresses, because that range is inside the allowed IPv6 space. This applies to the LAN ranges above as well as to `deny`; province does not close it.
- Other `100.64.0.0/10` (carrier-grade NAT) destinations are closed too, such as a provider's internal services in that range.
- Tailscale cannot connect directly to peers on the LAN (it falls back to their public endpoints or a DERP relay), so a laptop on the same LAN reaches the env a little more slowly.
- If the network is changed later (a new `ipv4.address`), the ACL still allows DNS and DHCP to the old address: destroy the env and create it again so the ACL follows.
- An env whose create failed with "Network ACL not found" (a project on an Incus older than the version above, with a province that did not check it) is removed with `env destroy <name> --yes`; then upgrade Incus or remove `project:` and create it again.

## Untrusted hosts

`untrusted: true` makes a host for code nobody vouches for, such as AI agents; the rules live in the site config, not in flags an agent could leave out. On such a host every env is a VM, the host must be `isolated: true`, every env gets a TTL (`max_ttl`, default `24h`, is both the default and the cap), and `--expose`, `env expose`, `--protect` and `env protect` are refused; a ttl that is counting cannot be renewed. `env show` reports `"untrusted": true` and the env's `tailscale_tag`. Docker is allowed: a VM needs none of the container `security.*` keys for it (see `BuildInstancePost` in `internal/incus/spec.go`).

Give the host a `tag` of its own when the site has other hosts (the config refuses a shared one), grant that tag nothing as a source and no `funnel` nodeAttr in the tailnet policy, and give the host an auth key tagged with it only, in its own `auth_key_env` (the config refuses a trusted host's). Root in the guest can run `tailscale funnel` itself; only the tag's policy stops it. See [Untrusted hosts](../README.md#untrusted-hosts) for the policy snippet and the limits.

## Agent host

An agent host is one Incus host where AI agents each get a throwaway untrusted VM: they create one, work in it over ssh, and destroy it. The agent runs on the host, as its own user, and keeps its git and GitHub credentials there. Secrets never enter the VM, and nothing is pushed from inside it. Agents follow [skills/province-agent-envs/SKILL.md](../skills/province-agent-envs/SKILL.md).

Give the agent a site config of its own with only untrusted hosts, and store it where the agent cannot write it:

```yaml
state_dir: ~/agent-state/province
user: dev
ssh_public_keys: [~/.ssh/id_ed25519.pub]   # plain-SSH fallback; Tailscale SSH is the default
tailscale: { tag: "tag:agent" }
defaults: { cpu: 2, ram: 4096, disk: 20, recipe: agent }

hosts:
  - name: agent
    backend: incus
    remote: local               # the host's own Incus
    network: incusbr0           # a managed bridge, needed by isolated
    isolated: true
    deny: [203.0.113.7]         # the home router's public IP (hairpin NAT); see Isolated envs
    untrusted: true
    tag: "tag:agent"
    auth_key_env: TS_AUTHKEY_AGENT  # a key tagged tag:agent only, kept apart from TS_AUTHKEY
    max_ttl: 72h                # default and longest --ttl
    free_page_reporting: true   # long-lived VMs give freed memory back

recipes:
  agent:
    packages: [rsync, git]      # rsync copies code in; add the tools your tasks need
```

With one host, `env create` needs no `--host`. To cap how many VMs agents can run, set a `project` with `limits.instances`, `limits.cpu` and `limits.memory`; an isolated host with a project needs Incus 6.0.6 or later, 6.22 or later outside the 6.0 LTS (see [Isolated envs](#isolated-envs)). A restricted project then also needs the setting described in [Free page reporting](#free-page-reporting) for `free_page_reporting`.

Tailnet policy: `tag:agent` gets no grants as a source and no `funnel` nodeAttr, so a VM cannot reach anything on the tailnet or publish itself (see [Untrusted hosts](../README.md#untrusted-hosts) for the snippet). The host itself is a tailnet node with its own tag, here `tag:agent-host`. It needs a grant and an `accept` SSH rule into `tag:agent`, because an unattended agent cannot answer a `check` prompt:

```json
"tagOwners": { "tag:agent": ["autogroup:admin"], "tag:agent-host": ["autogroup:admin"] },
"grants": [ { "src": ["tag:agent-host"], "dst": ["tag:agent"], "ip": ["22"] } ],
"ssh": [ { "action": "accept", "src": ["tag:agent-host"], "dst": ["tag:agent"], "users": ["dev"] } ]
```

The agent's auth key, in `TS_AUTHKEY_AGENT` (the host's `auth_key_env`), is reusable, ephemeral, pre-approved and tagged `tag:agent` only (see [Tailscale setup](../README.md#tailscale-setup)); `tag:agent` owns no other tag. Its own variable keeps it apart from a `TS_AUTHKEY` for your trusted tag in the same shell, and on a site that also lists trusted hosts the config refuses an untrusted host that shares their key. Ephemeral matters here: do not give the agent a `TS_API_KEY`, which could delete other devices. Without it, `env destroy` logs the VM out of the tailnet, so its ephemeral node goes, but still warns `NOT revoked (TS_API_KEY is not set)`: that warning is expected here. Only a VM whose logout failed stays listed offline until Tailscale removes it.

A TTL only marks an env as expired. Remove expired envs with a daily systemd user timer for the agent's user. It needs no secrets. Change the paths to match your host:

```ini
# ~/.config/systemd/user/province-gc.service
[Unit]
Description=Destroy expired province envs

[Service]
Type=oneshot
Environment=PATH=/usr/local/bin:/usr/bin:/bin
Environment=PROVINCE_CONFIG=/etc/province/agent.yaml
ExecStart=/usr/local/bin/province env gc --yes --json
```

```ini
# ~/.config/systemd/user/province-gc.timer
[Unit]
Description=Daily province env gc

[Timer]
OnCalendar=daily
Persistent=true

[Install]
WantedBy=timers.target
```

```sh
systemctl --user daemon-reload
systemctl --user enable --now province-gc.timer
loginctl enable-linger "$USER"   # run user timers without a login session
```

`PATH` must include `incus`, which province falls back to when it cannot reach the Incus API directly. `journalctl --user -u province-gc` shows each run's JSON.

## Pre-baked images

Most of a VM's bootstrap installs the same packages every time: base packages, Tailscale and, with `--docker`, Docker. A pre-baked image already has them, and bootstrap skips whatever is installed, so it has much less to do. Bake one per kind: an image made from a VM serves VMs only. The image's disk is its size (`--disk`, 4 GiB by default): an env from it needs at least that much `--disk`, and Incus refuses a smaller one.

```sh
# --host is a host from the site config; the image is published on its remote and project
province image bake --host box --alias province/debian-13
province image bake --host box --alias province/debian-13-docker --docker
```

`--kind lxc` bakes a container image instead (default `vm`), `--base` starts from another image than the host's `image:`, and `--disk`/`--ram` size the builder (default the host's `bake_disk`/`bake_ram`, 4 GiB and 2048 MiB). An existing alias is reused unless you pass `--force`.

Then point the host at it, with the alias only (no `images:` prefix), so Incus looks it up on the host's own remote:

```yaml
hosts:
  - { name: agent, backend: incus, remote: box, network: incusbr0, isolated: true, untrusted: true, image: province/debian-13 }
```

What the bake does, so you can do it by hand without province. Each phase is its own `incus exec … bash -s`, so a failed one stops the bake before anything is published:

1. `incus launch images:debian/13 box:province-bake --vm -d root,size=4GiB` and wait until `incus exec` answers.
2. Install: run the install functions of `internal/bootstrap/bootstrap.sh` in it (`wait_network`, `install_base`, `setup_locales`, `install_tailscale`, and for Docker `docker_package`, then `systemctl disable --now docker.service docker.socket containerd.service`), with `P_TUN=device` (native kernel `/dev/net/tun`) for VMs or the site's `tailscale.tun` for containers. No auth key, no user, no tailnet join.
3. Recipe, only with `--recipe` (see [Bake an image per project](#bake-an-image-per-project)): the lines `province recipe bake-vars <recipe>` prints, `useradd -m -s /bin/bash <user>` (no SSH key, no sudo), then `internal/bootstrap/recipe.sh` unchanged. Only then does the image have a user.
4. Script, only with `--script`: copy the hook and each `--input` to `/run/province-bake/` and run the hook there as root.
5. Boot on one vCPU (`internal/bake/boot-cpus.sh`, VMs only; skipped for `--kind lxc`): sets `GRUB_TIMEOUT=0` and `GRUB_TIMEOUT_STYLE=hidden`, adds `maxcpus=1` on the kernel command line, and installs `province-cpus-online`, which `incus-agent.service` pulls in to bring the other vCPUs online once the agent is up. On a nested-KVM host a VM with 2 vCPUs reached its agent in a median 28 s against 14 s with 1, and the slowness lasted the whole boot; once booted it ran normally. With this an env reaches its agent as fast as with one vCPU and the bootstrap still gets all of them; `env create` checks that every vCPU is online after the bootstrap and fails if one is not. With one vCPU it does nothing, and an image without `update-grub` boots as before.
6. Seal it: stop `tailscaled` and empty `/var/lib/tailscale`, remove `/run/province-bake`, `apt-get clean`, remove `/var/lib/apt/lists/*` and `/etc/ssh/ssh_host_*`, install and enable `province-ssh-hostkeys.service` (a oneshot `ssh-keygen -t ed25519 -f /etc/ssh/ssh_host_ed25519_key -N ""`, `Before=ssh.service`, only while `/etc/ssh/ssh_host_ed25519_key` is missing), disable slow background boot timers (`systemd-networkd-wait-online.service`, `apt-daily.timer`, `apt-daily-upgrade.timer`, `man-db.timer`, `e2scrub_all.timer`), empty `/etc/machine-id`, vacuum the journal, `fstrim -a`. Each clone then gets its own machine-id (and so its own DHCP identity), ed25519 SSH host key made at its first boot before ssh starts, and Tailscale node.
7. `incus stop`, `incus publish box:province-bake box: --alias province/debian-13 --reuse --compression none`, `incus delete box:province-bake`. Uncompressed, because every create unpacks the image: on a `dir` pool `incus init` of a VM took 3.2 s from it against 4.9 s from a compressed one, for an image a few MiB larger.

Baked VM images configure Tailscale for native kernel `/dev/net/tun`; container images use the site's `tailscale.tun` setting. With `--docker`, Docker is in the image but disabled: an env created with `--docker` enables it, and one without does not run it. The bake generates the locales your site's `guest_locales` lists, so bootstrap does not install them again. To bake a recipe's packages, pass `--recipe` (see [Bake an image per project](#bake-an-image-per-project)).

The image has no apt package lists (they would be stale by the time an env uses them). Bootstrap and a recipe's `packages` run `apt-get update` themselves when they install something, but a recipe `run` step that calls `apt-get install` must run `apt-get update` first, as it should on any image.

**Storage pool.** On a `dir` pool every create copies the whole image onto the new instance's disk (about 3 s per VM, uncompressed). A copy-on-write pool (`zfs` or `btrfs`) keeps an unpacked copy of the image and clones it per instance, which should make that step close to instant; province has not measured it yet. Set the host's `storage_pool` to such a pool to try it.

The image is a cache, not the source of truth: bootstrap still runs on every create and installs what is missing, so a stale image costs time, not correctness. It does not refresh itself the way `images:debian/13` does, so rebake it on a schedule (weekly, say) to pick up security updates. The image is published in the host's project, where its envs are created.

### Bake an image per project

**No secrets in an image, ever.** An image is shared: every env created from it gets a copy of everything the bake wrote, and on an agent host those envs run code nobody has read. Never put a token, an auth key, a private key, an `.npmrc` or `.netrc` with credentials, or a private registry login into a recipe or a bake script, not even to delete it before the seal: a deleted file can survive in the image's disk blocks. A project that needs a credential to fetch its dependencies does not get a warm cache; its envs install at create, where the agent's rules apply.

On a stock or base image, an env is ready in under a minute, but the project's install (`pnpm install`, say) then downloads everything again. A project image carries a recipe's packages and tools and a warm dependency cache, so the install mostly reads from disk:

```sh
# on the agent host; agent.yaml is the agent's site config
province --config agent.yaml image bake --host agent --alias province/web \
  --recipe web --disk 8 \
  --script warm-pnpm.sh --input /path/to/project/pnpm-lock.yaml
```

```yaml
# the parts of the agent site config that matter here
defaults: { recipe: web }
hosts:
  - { name: agent, backend: incus, remote: local, network: incusbr0, isolated: true, untrusted: true, max_ttl: 72h, image: province/web }
recipes:
  web:
    packages: [rsync, git]
    tools: { node: "22.12.0", pnpm: "9.15.0" }
```

- **Which image an env gets:** the host's `image:`, or with [`bake: auto`](#automatic-bake-bake-auto) the image baked for its recipe on top of it; nothing else. There is no `env create --image`, so agents never pick an image.
- **Several projects:** either one image for all of them, from a superset recipe that `include`s each project's recipe, or one agent site config per project, each with its own host `image:`, `state_dir` and gc timer. Several hosts in one config would need `--host`, which the [agent skill](../skills/province-agent-envs/SKILL.md) forbids.
- **What `--recipe` bakes:** the recipe's packages (version pins included) and its mise tools, includes merged, for the site's `user:`. Never its dotfiles (personal) or its `run` commands (they use the env's hostname and enable services). `province recipe bake-vars <recipe>` prints exactly what goes in; it reads only the site config.
- **The recipe still runs at create.** Bootstrap and the recipe run on every create and install whatever is missing, so a stale image costs time, not correctness. Everything an env needs must be in the recipe: the script only warms caches. Pin tool versions exactly (`22.12.0`, not `22` or `latest`), or the recipe may resolve a newer one at create and install it again.
- **The user:** `recipe bake-vars` refuses a site config without `user:`, so the image never depends on who ran the bake. The bake creates the site's `user:` with no SSH key and no sudo; bootstrap adds those at create. An env with another user installs the tools again.
- **Disk:** a recipe and a cache need room, so raise `--disk`. Envs from the image need at least that much `--disk`.
- **Rebake** weekly for security updates, and when the lockfile changes. A failed bake publishes nothing and keeps the old image.

The script (`--script`) is a hook you write. It is copied with each `--input` file to `/run/province-bake` (tmpfs, not the image disk) and runs there as root, with stdin closed. With `--recipe`, `P_USER` is set to the site's user, who has the recipe's tools; without it there is no user. Rules for it:

- **Download only.** The builder is not isolated, and whatever the bake leaves on disk is in every env. Fetch packages (`pnpm fetch`, `go mod download`); never run project code, build scripts or package install scripts.
- **No secrets,** as above.
- Run the download as `$P_USER`, from a directory under the user's home, with the mise shims on `PATH`, and delete that directory afterwards: the cache stays, the copy of the lockfile does not.
- Pin the package manager's major version the project uses, so the cache matches what the env's install expects.

```sh
# warm-pnpm.sh: fills the user's pnpm store from the lockfile, runs no package scripts
home=$(getent passwd "$P_USER" | cut -d: -f6)
dir="$home/.province-warm"
install -d -o "$P_USER" -g "$P_USER" "$dir"
install -o "$P_USER" -g "$P_USER" -m 0644 pnpm-lock.yaml "$dir/"
sudo -u "$P_USER" -H env -C "$dir" PATH="$home/.local/share/mise/shims:$PATH" \
  pnpm fetch --ignore-scripts
rm -rf "$dir"
```

In the env, install from the store with `pnpm install --frozen-lockfile --prefer-offline` (or `--offline`, which fails if the store lacks a package).

To measure what the image saves on your host, `bash scripts/measure-bake.sh --help` alternates envs from the base and the project image and reports the median `timings_ms` and install times. It creates and destroys real envs: run it yourself, not from an agent.

### Automatic bake (`bake: auto`)

Baking by hand means remembering to rebake when the recipe changes. With `bake: auto` on an Incus host, `env create --apply` does it:

```yaml
hosts:
  - { name: agent, backend: incus, remote: local, network: incusbr0, isolated: true, untrusted: true, image: images:debian/13, bake: auto }
```

- **Which image:** both VM and container envs with a recipe are created from `province/auto/<recipe>-<hash>` on the host's remote and project. The hash covers the guest kind (`vm` or `lxc`), the host's `image:` and its resolved local/cached base-image fingerprint (when cached or local on the host, so an updated base image triggers a rebake and marks older auto images stale), the builder disk size (`bake_disk`), and every byte the bake runs: bootstrap's install functions, the recipe's packages and tools (includes merged), the site's `user:`, `guest_locales`, Docker (an env with `--docker` gets an image with Docker installed and disabled), `tailscale.tun` (for containers), `boot-cpus` (for VMs), and the seal. A change to any of them is a new image; the same content reuses the image. A province upgrade that changes `bootstrap.sh` or the recipe script therefore rebakes every recipe's image at its next create. Dotfiles and `run` commands are never baked, so they do not change it.
- **The first create** of a recipe bakes the image (a few minutes: `province: baking image …`, one line per phase), then creates the env from it. The next ones find it and skip the bake (`province: using image …`). A plan only says which it would be. `--json` has `image: {"alias","action":"baked"|"reused","bake_ms"}` and a `bake` entry in `timings_ms`.
- **What it bakes** is exactly what `province image bake --recipe <recipe>` bakes (both run the same code): the same phases, the host's `bake_disk`, no `--script` hook and so no warm dependency cache. For a cache, bake by hand and set `image:` to it; `bake: auto` then bakes the recipe on top of that image.
- **Not baked:** an env with no recipe gets the host's `image:`. For VM envs, `--disk` must be at least the host's `bake_disk` (default 4 GiB), or it is refused; container envs have no minimum disk floor.
- **An env keeps its image.** The image is recorded when the env is applied and kept from then on (dry-run plans write nothing), so re-running `--apply` after a recipe change bakes nothing and does not replace the guest.
- **Concurrent creates** bake once: the bake holds a lock (`<state_dir>/.locks/<hash>.bake.lock`), and a create that finds it held waits, then uses the image the other one published. The lock is per `state_dir` on one machine: two site configs with different `state_dir`s on one host can bake the same image at once, and the second publish fails (its create then fails; re-run it). Likewise `image prune` knows only its own config's recipes: with two site configs on one remote, each one's images are stale to the other's prune.
- **The builder** instance (VM or container matching the env's kind, 2 vCPUs, `bake_ram` MiB RAM — default 2048) gets its root disk on the host's `storage_pool` and, when set, its eth0 on the host's `network`, so a project whose default profile has neither still bakes. It is not isolated, even on an `isolated` host.
- **A failed bake** publishes nothing and creates nothing; the builder instance (`province-bake-…`) is deleted, also on Ctrl-C. Re-run the create.
- **Stale images** pile up as recipes change. `province image list` shows the `province/auto/` images of each Incus remote and project (once, under its first host), `current` or `stale`; `province image prune` lists the stale ones and `--yes` deletes them. Stale means no create on any host of that remote and project would use it now: its recipe is gone, renamed or changed, or no host there has `bake: auto` any more. Prune never touches an image without the `province/auto/` prefix, and deletes only the alias when the image has others. Envs created from a pruned image keep running.
- **Security updates:** the image does not refresh itself. Prune and let the next create rebake (`image prune --yes` only drops stale images; to force a rebake of a current one, `incus image delete <remote>:<alias>`).
- **No secrets,** as above: the bake runs with no auth key and no tailnet state, and the seal refuses a builder that is on the tailnet.

## Free page reporting

A VM's QEMU process keeps every page the guest has touched: when the guest frees memory, the host does not get it back until the VM stops. `free_page_reporting: true` on an Incus host turns on virtio-balloon free page reporting in its VMs: the guest reports the pages it frees and QEMU drops them, so a long-lived VM's host memory falls back after a spike (on a test host, a 2 GiB VM went from about 1.9 GiB back to about 0.4 GiB within 30 s of freeing 1.5 GiB). It is off by default and does nothing for containers. Turn it on for a host of long-lived agent VMs. An env takes the host's setting when it is applied and keeps it from then on: turning it on or off changes envs applied after that, not running ones (destroy one and create it again to change it).

Incus has no config key for it, so province sets `raw.qemu.conf` on Incus' own balloon device:

```
[device "qemu_balloon"]
free-page-reporting = "on"
```

A project with `restricted=true` refuses `raw.qemu.conf` unless it also sets `restricted.virtual-machines.lowlevel=allow`:

```sh
incus project set box:tasks restricted.virtual-machines.lowlevel=allow
```

The cost: that setting lets every client trusted for the project set any raw QEMU option (`raw.qemu`, `raw.qemu.conf` and the other low-level VM keys) on any instance there, which reaches the QEMU process on the host. On an agent host the agent holds such a client certificate, so turning this on trusts the agent with QEMU's options, not only with province's. Weigh that against the memory before you set it. Page cache counts as used memory in the guest, so the host gets it back only once the guest drops it (under memory pressure, for example).

## Limits

- Turning `untrusted` on for a host applies to envs created after. An existing env is refused `env expose` and `env protect`, and its next `env create` is refused when its kind, ttl, recorded tailnet tag, `expose_port` or `protected` breaks the host's rules: destroy it and create it again. An env protected before the host turned untrusted stays protected, and `env gc` skips it, until someone runs `env protect --off`.
- Incus is the only backend. Legacy Proxmox records from v0.1.x (with `backend: proxmox`, a `vmid`, or a Proxmox `node`) are refused rather than misread as Incus, pointing to `proxmox-transport`.
