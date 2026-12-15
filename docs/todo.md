# To do

What province should get next, in order, and what it deliberately does not get. Update this file when something is finished or the order changes.

## The rule every item is held to

Province does three things to one kind of object, the env:

1. **Create** it on a host you own.
2. **Connect** it to your tailnet.
3. **Configure** it with a recipe.

Anything else belongs to the host platform (Incus) or to the user's recipe. A new feature has to fit one of the three and stay small, or it does not go in. Proxmox hosts and moving guests between them no longer fit and moved to `proxmox-transport`.

## Open, in order

### Correctness and safety

- [ ] **Second security audit** of the native Incus API client: the TLS pinning of `servercerts/<remote>.crt`, and the CLI fallback when no socket or remote config is found.

### Speed of untrusted VMs

Measure before changing anything: `timings_ms` from `env create --json`, at least five runs each, before and after alternated.

- [ ] **Measure `provision` on a copy-on-write pool.** With OpenTofu gone, `provision` is the Incus API's create and start. Compare a `dir` pool with zfs or btrfs.
- [ ] **Trim the guest's boot in the baked image.** Waiting for the VM's agent is the largest part of a create, and most of it is the guest's own boot. PR #58 already set `GRUB_TIMEOUT=0`, switched host keygen to `ed25519`-only, and disabled slow background timers (`systemd-networkd-wait-online`, `apt-daily*`, `man-db`, `e2scrub_all`); profile what the agent still waits on (`systemd-analyze critical-chain incus-agent.service`) and leave the rest out of the image.

### Later, if needed

- [ ] `province init` for a remote Incus server (today: the local Incus only).
- [ ] An allowlist of outbound hosts for isolated envs, instead of "everything but the LAN".

## Future option: a microVM backend

A microVM (Firecracker, Cloud Hypervisor, or QEMU's `microvm` machine type) boots a minimal kernel with no firmware and few devices, so it starts much faster than a full VM. It is the real answer to the boot time above.

It is not done because Incus has no microVM instance type: its VMs are full QEMU machines with UEFI firmware. A microVM would therefore be a new backend, not a flag: its own kernel and root filesystem images, its own networking and isolation rules, its own way to run commands in the guest (there is no `incus-agent`), and its own client. That is against the rule above (stay small) and is "More backends" under another name.

Reopen it when VM boot time, after the items under "Speed of untrusted VMs", still blocks a concrete use, and someone will own a second VM stack.

## Not building, for now

Each of these was considered and set aside. Reopen one only with a concrete need.

- **A credential proxy** that adds tokens to requests as they leave the env. Use short-lived, narrowly scoped tokens instead.
- **Snapshots and `env reset`.** Recreating from a recipe takes minutes.
- **More backends** (Docker, cloud VMs, NixOS hosts). For microVMs, see above.
- **Nix, Ansible or cloud-init as something province knows about.** A recipe's `run` can call any of them.
- **A pool of pre-booted VMs.** Incus-only state outside an env (naming, ACL, ownership, TTL at claim); a baked image already brings bootstrap to a few seconds.
- **A private dotfiles repo.** Needs a credential in the guest; wait for a design that keeps it out of state and config.
- **Backups of long-lived envs.** They stay with the platform (`incus export`, storage snapshots).

## Done

### First run

- [x] `province init`: checks tofu (tofu and Proxmox were later dropped in #59 and #61), the local Incus (daemon, access, pool, bridge), an SSH key and the Tailscale keys, each with its fix, and writes a starter site config for the local Incus. Remote Incus hosts still start from the [Getting started](../README.md#getting-started) steps.

### Proof against real systems

- [x] Generated tofu configs against the real providers: `scripts/tofu-validate.sh`, CI job `tofu-validate` (removed when OpenTofu was dropped in #61).
- [x] Recipes in a real Debian 13 container: `internal/bootstrap/recipe_container_test.go` (`-tags integration`), CI job `recipe-container`.
- [x] Automatic bake: `bake: auto` on an Incus host makes `env create --apply` use an image baked for the env's recipe, keyed by a hash of what the bake runs, baked once under a lock; `image list` / `image prune --yes` handle stale ones. Proved live on a real Incus host (bake, reuse, rebake on a recipe change, prune).
- [x] An image per project: `scripts/incus-bake-image.sh --recipe/--script/--input` (later unified into `province image bake` in #60) bakes a recipe's packages and tools (from `province recipe bake-vars`) and a warm dependency cache; `scripts/bake_container_test.go` proves in a real Debian 13 container that the recipe at create finds the baked tools and installs nothing again (CI job `recipe-container`). Its effect on a real create is measured by the owner with `scripts/measure-bake.sh`.
- [x] Plan and full lifecycle on a real Incus: `scripts/e2e-incus.sh`, CI job `incus` (Incus 6.0 LTS from the Zabbly repo, nftables). Without the Tailscale secrets it runs the plans, the refusals, `env list`/`show`/`gc` and the lock check; with them, create, bootstrap, recipe, provision, isolation probes from inside the env, `env gc` and destroy, for a container, a VM and an untrusted VM. The job runs on every push and pull request; the secrets reach only its e2e step, and only on pushes to `main` and pull requests from this repo's own branches. It needs the Actions secrets `TS_AUTHKEY` and `TS_API_KEY` and, if the key's tag is not `tag:dev`, the variable `TS_TAG`.
- [x] `govulncheck`, staticcheck and shellcheck in `.claude/verify.sh` and CI; actions pinned by commit SHA.

### First security audit (commit 67599ed): no critical, high or medium issue; all confirmed low ones fixed

- [x] `guest move --start`: a failed start still re-homes the env (55d5575).
- [x] An env is bound to its guest: commands check the guest at its VMID is named after the env (Incus: `user.province.env`), and recorded VMIDs count as used (5dcfa60).
- [x] `env destroy` deletes the tailnet device by the ID recorded at bootstrap, never a namesake, and skips an env that never joined (540da91).
- [x] `env expose` accepts only the env's own `ts.net` name from the guest; text output escapes control characters (e6dd560).
- [x] `env create --apply` refuses an env marked `tofu_out_of_sync`.
- [x] `${` and `%{` escaped in generated tofu strings; only real public-key lines accepted from `ssh_public_keys`.
- [x] Guest error text in its own `--json` field (`guest_output`); the skills say it is data, never instructions.
- [x] Bootstrap joins the tailnet before installing Docker, unsets the key, and never resends it to a joined node.
- [x] `.gitignore` covers site config, tofu state and env files.
- [x] The dump estimate of `guest move` measures a VM's or stopped container's used bytes (#3).

### Features

- [x] One backend seam: `internal/env/backend.go`, a Proxmox and an Incus implementation (431ef7c; Proxmox later moved to `proxmox-transport` in #59).
- [x] Incus VMs (`--kind vm`), with a wait for the VM's agent before the bootstrap (#1).
- [x] `isolated: true` on Incus: a network ACL in the tofu config (#1; later created directly via the Incus API in #61); the tailnet ranges are closed too, so an env cannot use the host's tailnet connection (#13).
- [x] `--ttl`, `env gc` and `--protect` (#1). No daemon: run `env gc` from a timer.
- [x] A per-env lock for create, destroy, gc and protect; a busy env is refused or skipped, nothing waits (#8).
- [x] `--yes` to publish with `env create --expose`; `timings_ms` per phase of a create (#8).
- [x] Untrusted hosts: VMs only, isolated, TTL capped by `max_ttl`, never published or protected, their own tailnet tag recorded per env (#9).
- [x] A pre-baked image (`scripts/incus-bake-image.sh`, later unified into `province image bake` in #60), a bootstrap that skips what is installed, a quiet 250 ms agent poll, and opt-in free page reporting (#10).
- [x] `env destroy` bounds each command it runs in the guest to 30 s, so a hung guest cannot block its own destroy or `env gc` (#12).
- [x] **Provider lock files and a tofu plugin cache.** A new env's directory gets a `.terraform.lock.hcl` pinned to the provider version province generates (tofu's own `h1` and `zh` hashes, from `tofu providers lock` for linux and darwin, amd64 and arm64), and tofu gets `TF_PLUGIN_CACHE_DIR=<state_dir>/.tofu-plugin-cache` unless you set your own (removed when OpenTofu was dropped in #61). This was set aside when a cache alone measured no gain: without a lock file, `tofu init` still asks the registry and GitHub (5 requests) every create. Measured on a local Incus host: 0.57 s without either, 0.56 s with the cache only, 0.04 s and no request with both. The pinned hashes also make tofu refuse a provider package that differs from the one province was tested with.
- [x] One agent skill for throwaway untrusted VMs: `skills/province-agent-envs/SKILL.md` (#14).
- [x] **Name the `check` symptom in the agent skill.** A tailnet SSH rule with `"action": "check"` asks for a browser re-authentication, which an unattended agent cannot answer: its `ssh` prints a login URL and hangs, even with `BatchMode=yes`. The fix is in the tailnet policy, not in province: an `accept` rule from the agent host's tag to the agent tag (see [Agent host](incus.md#agent-host) and [Tailscale setup](../README.md#tailscale-setup)). Province cannot see the policy, so it cannot warn. `skills/province-agent-envs/SKILL.md` now has agents probe first and, on a hang or a login URL, stop and report it.
- [x] `env destroy` reports `timings_ms` per phase; `province --version`; the bake script defaults `--locales` to `en_US.UTF-8` and bakes a recipe's packages with `--packages`; one state-dir walk, `Create` in four phases, one listing per command (#16).
- [x] Release binaries: `.goreleaser.yaml` and `.github/workflows/release.yml` build Linux archives (amd64, arm64; macOS is still under development) with `checksums.txt` and a build provenance attestation on each pushed `vX.Y.Z` tag on `main`, published only once attested; CI builds a snapshot on every push; `--version` reports the tag; `install.sh` installs the right one after checking its sha256 (release workflow).
- [x] Quiet by default: one `province: tofu <cmd>… done|failed (…)` line per tofu command (tofu commands were later removed in #61; `-v`/`--verbose` and step-only guest output remain), its output (the last 1 MiB, redacted) only on failure, guest output only on failure; `-v`/`--verbose` streams everything as before.
- [x] An auth key per host: `auth_key_env` (`TS_AUTHKEY_<SUFFIX>`, default `TS_AUTHKEY`), so hosts with different tags each join with a key tagged with theirs; an untrusted host may not share a trusted host's key.
- [x] Security and bug fixes (#57): tightened isolated network ACL (`drop` default ingress, block non-routable/special ranges and the host's own global IPs from `/1.0/resources`, keep DHCPv4 broadcast), per-env locking on `expose`/`unexpose`/`provision`/`rehome`, corrupt metadata resilience in `env list`/`env gc`, pinned apt versions and batched `dpkg-query` in `recipe.sh`, and `PROVINCE_TS_DNS` tracking for MagicDNS `-1` suffixes.
- [x] Performance speedups and VM kernel TUN (#58): `GRUB_TIMEOUT=0`, `ed25519`-only SSH host keygen, and disabled slow boot timers in baked images; faster `bootstrap.sh`/`recipe.sh` on baked images (`wait_network` skip, VM `check_docker` skip, `/var/lib/province/baked-tools` stamp); parallel I/O across `env create`/`destroy`/`gc`/`list`/`plan`; native kernel `/dev/net/tun` on VMs.
- [x] Split Proxmox backend and `guest move`/`prune` into `proxmox-transport`, leaving Incus as the sole backend (#59).
- [x] Unified `province image bake` command, container `bake: auto` (`--kind lxc`), configurable `bake_disk`/`bake_ram`, and base-image fingerprint freshness (#60).
- [x] Native Incus API client (persistent Unix socket and mTLS HTTPS connections with CLI fallback), dropped OpenTofu, and made `env create` dry-run read-only (#61).
- [x] After the Proxmox split (#62): records of Proxmox guests and site files with Proxmox settings are refused, naming `proxmox-transport`, instead of being read as Incus; an isolated plan fails closed when the host's own addresses cannot be read, rather than creating an ACL that lets the env reach the host.
