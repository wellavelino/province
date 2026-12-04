# Benchmarks

How long an untrusted Incus VM takes to create, and what it costs the host in RAM. Each change to make it faster or smaller is measured against the version before it, in the same session.

## How to run

`scripts/bench-incus.sh` runs on an Incus host, against its `local` remote. It creates envs with `province env create --apply` on an agent-only site config it writes itself (one `untrusted: true`, `isolated: true` host on `incusbr0`), measures each, destroys it, and writes one JSON line per run:

```json
{"label":"base","run":1,"case":{"kind":"vm","ram_mib":1024,"cpu":1,"disk_gib":8,"docker":false,"image":"","cold":false},
 "ok":true,"error":null,"wall_ms":34143,"timings_ms":{"tofu_init":1194,"tofu_apply":4732,"prepare":12197,"bootstrap":15889,"total":34136},
 "host_qemu_rss_mib":898,"guest":{"total_mib":945,"used_mib":331,"buffcache_mib":463},"guest_disk_used_mib":934,
 "guest_boot":{"kernel_ms":4420,"userspace_ms":4634,"total_ms":9054},"destroy_ms":5120, ...}
```

- `prepare` is the wait for the VM's agent (boot); `bootstrap` installs packages and Tailscale and joins the tailnet.
- `host_qemu_rss_mib` is the RSS of the VM's QEMU process, read 5 s after the create (`BENCH_SETTLE`).
- `guest_boot` is `systemd-analyze time` in the guest.
- Province's stderr, one timestamped line per line, goes to a `.log` next to the JSONL: it times each bootstrap step. It can name tailnet addresses, so keep it out of the repo.

```sh
export TS_AUTHKEY=...  # tagged, ideally ephemeral; TS_TAG names its tag (default tag:dev)
export TS_API_KEY=...  # so destroy and the exit trap remove tailnet nodes
scripts/bench-incus.sh --runs 5 --ram 1024,2048 --label base --out base.jsonl
scripts/bench-incus.sh --runs 1 --cold --label base --out base-cold.jsonl   # deletes cached images first
scripts/bench-incus.sh --runs 5 --image province/debian-13 --province ./province-new --label new --out new.jsonl
scripts/bench-incus.sh --summary base.jsonl new.jsonl                       # median (min-max) table
```

### A throwaway Incus server

`scripts/bench-sandbox.sh` runs all of this in a privileged Docker container (Debian 13, Incus 6.0 LTS, QEMU, nftables) on any Linux machine with Docker and KVM, nested KVM included. Nothing is installed on the machine itself. It needs the `vhost_vsock` module (`sudo modprobe vhost_vsock`) for the VM agent.

```sh
printf 'TS_AUTHKEY=%s\nTS_API_KEY=%s\n' "$TS_AUTHKEY" "$TS_API_KEY" | scripts/bench-sandbox.sh up --secrets-stdin
scripts/bench-sandbox.sh push ./province                 # static builds: CGO_ENABLED=0 go build ./cmd/province
scripts/bench-sandbox.sh push "$(command -v tofu)" tofu
scripts/bench-sandbox.sh run --runs 5 --ram 1024 --label base --out /root/out/base.jsonl
scripts/bench-sandbox.sh fetch ./results
scripts/bench-sandbox.sh down                            # removes the container and leftover bench-* tailnet nodes
```

Keys reach the container on stdin, never on a command line. Push two builds under different names (`push ./province-new province-new`) and alternate them run by run (`--runs 1` in a loop), so drift on the host hits both alike.

### Protocol

- Before and after in the same sandbox, interleaved, at least 5 runs each.
- Report the median and the range. A change counts when its phase's median moves by more than the baseline's spread for that phase; otherwise it is "within noise".
- Raw JSONL stays outside the repo; only these tables come in.

## Baseline

Measured 2026-12-03 and 2026-12-04 on one development machine: Debian 13, nested KVM, 12 vCPUs, 15 GiB RAM; Incus 6.0.4 with nftables and the `dir` storage pool (`incus admin init --minimal`) inside the throwaway container; `images:debian/13`; 1 vCPU, 8 GiB disk, an untrusted isolated host.

2026-12-03, an earlier version of the same bench:

- Plain VM, image cached: 37.7-45.2 s. tofu apply 3.4-3.8 s, prepare 16-20 s, bootstrap 17.5-26 s. First run with the image download: 55.7 s.
- Host QEMU RSS about 930-990 MiB with 1 or 2 GiB of guest RAM. The guest uses about 300 MiB plus about 460 MiB of page cache. Disk 933 MiB.
- A VM with `--ram 6144 --cpu 4 --docker` running a web app's development stack (databases, API, workers): create 152 s, of which bootstrap 117 s, mostly Docker's installer. Host QEMU RSS rose from 2.0 to 6.3 GiB and never came back down until destroy.
- Five such agents at once would need about 20-31 GiB of host RAM.

2026-12-04, `scripts/bench-incus.sh`, median (min-max):

| case | ok | total s | tofu_init s | tofu_apply s | prepare s | bootstrap s | host QEMU RSS MiB | guest used MiB | guest cache MiB | disk MiB |
|---|---|---|---|---|---|---|---|---|---|---|
| VM 1024 MiB warm | 5/5 | 32.5 (32.1-48.1) | 0.6 (0.5-0.7) | 3.6 (3.5-5.2) | 12.3 (12.2-19.2) | 16.2 (15.6-23) | 908 (892-912) | 331 (295-340) | 463 | 934 |
| VM 2048 MiB warm | 5/5 | 34.9 (32.5-51.5) | 0.6 (0.5-1.2) | 3.5 (3.4-5.6) | 14.2 (12.1-28.3) | 16.5 (15.9-26.6) | 949 (932-964) | 310 (303-346) | 463 | 934 |
| VM 2048 MiB cold | 1/1 | 45.3 | 0.5 | 8.1 | 14.2 | 22.3 | 948 | 326 | 463 | 933 |

Where bootstrap goes on a stock image, from the timestamped log of one slow run (bootstrap 23 s): base packages 11 s, Tailscale's installer 11 s, the tailnet join 1-2 s. Almost all of it is package downloads and installs. The guest's own boot (`systemd-analyze`) is 8-12 s of the 12-14 s `prepare`.

1 GiB is no slower than 2 GiB and costs about 40 MiB less host RSS at idle.

## Pre-baked image and faster agent polling

2026-12-04, one sandbox, the four builds alternated run by run, 1 GiB VMs, image cached, median (min-max) of 5:

- **A**: before this change (stock `images:debian/13`).
- **B**: after it, stock image: bootstrap skips nothing it did not before, so it should match A.
- **C**: after it, pre-baked image (`scripts/incus-bake-image.sh`), but polling the agent every 2 s as before.
- **D**: after it, pre-baked image, polling every 250 ms.

| build | total s | tofu_apply s | prepare s | bootstrap s | host QEMU RSS MiB | guest used MiB | guest cache MiB | disk MiB |
|---|---|---|---|---|---|---|---|---|
| A before, stock | 41.4 (37.7-52.5) | 6.9 (4.9-8.1) | 14.2 (14.2-16.2) | 18.4 (17.8-28.5) | 900 (896-909) | 298 | 463 | 934 |
| B after, stock | 41.1 (39.8-49.6) | 7.2 (5.7-9.6) | 13.5 (12.8-17.4) | 19.1 (17.3-27.4) | 900 (893-907) | 320 | 463 | 934 |
| C after, baked, 2 s poll | 31.9 (26.8-34.6) | 13.8 (7.7-14.9) | 14.4 (14.2-16.2) | 2.2 (2.1-5.4) | 503 (503-517) | 279 | 148 | 720 |
| D after, baked, 250 ms poll | 29.1 (24.5-46.2) | 8.7 (8-27.5) | 15.3 (12.5-16.6) | 3.2 (2.8-4.7) | 509 (507-515) | 280 | 149 | 720 |

What it shows:

- **Bootstrap: 18 s to 2-3 s** with the baked image. What is left: the joined probe, SSH host keys for the clone (about 1 s) and `tailscale up` (about 2.5 s).
- **Host RAM: 900 to about 505 MiB per idle VM.** Most of the old RSS was guest page cache filled by apt and the installers (463 MiB, now 149 MiB): the guest touched that memory once, and the host keeps it (see memory return, below).
- **tofu_apply goes up, 7 to 9-14 s** (runs from 5.8 to 27.5 s, with no first-run pattern). The cause is not established: the images are about the same size (367 against 348 MiB compressed), and the sandbox uses Incus' `dir` storage pool, which copies a full disk per instance; other pool drivers (ZFS, btrfs, LVM) clone the image instead and may not show it. Total still drops by about 10 s.
- **250 ms polling is within noise** here: `prepare` is the guest's boot (8-12 s by `systemd-analyze`), and the 2 s poll could cost 2 s at most. It stays, since it can only help, and the probe is now quiet (no "VM agent isn't currently running" line per try).
- A later session at the final commit, 4 runs each, alternated: the baked image gave a total of 20.9 s (20.4-28.9), bootstrap 2.7 s, host RSS 509 MiB. The same image published with `--compression none` made no difference. In both, `tofu_apply` was bimodal, about 4-7 s or 12-15 s, so most of the `tofu_apply` gap above is likely noise in this nested setup.
- B matches A: on a stock image the new bootstrap does the same work.

### With Docker

Same session, 2 GiB VMs, median (min-max) of 3, alternated. The Docker image is baked with `--docker` (Docker installed, disabled).

| case | total s | tofu_apply s | prepare s | bootstrap s | host QEMU RSS MiB | guest cache MiB | disk MiB |
|---|---|---|---|---|---|---|---|
| `--docker`, stock image | 58.3 (55.9-58.8) | 6.0 (5-7) | 13.2 (12.7-13.6) | 36.9 (36.9-37.9) | 1626 (1614-1626) | 1110 | 1549 |
| `--docker`, Docker image | 36.7 (34.4-36.8) | 12.9 (11.9-13) | 13.3 (12.1-13.4) | 9.7 (7.4-11.9) | 714 (710-715) | 287 | 1218 |
| no `--docker`, Docker image | 30.3 (29.8-31) | 13.9 (11.6-14.6) | 13.4 (12.8-13.4) | 3.0 (2.2-4.2) | 541 (535-543) | 150 | 1218 |

- Docker's installer was most of a `--docker` bootstrap: 37 s to 10 s; what remains is mostly starting Docker.
- Host RSS at idle: 1.6 GiB to 0.7 GiB, again mostly page cache from the install.
- An env without `--docker` from the Docker image costs about 36 MiB more host RSS than from the plain baked image (541 against about 505 MiB) and 500 MiB more disk, since Docker is disabled but present. One image for both kinds of env is fine; two images save a little.

## Memory return (free page reporting)

A VM's QEMU process keeps every page the guest has touched: when the guest frees memory, the host does not get it back. With `--ram 6144` and a web app's stack, host RSS rose from 2.0 to 6.3 GiB and stayed there until destroy.

`scripts/bench-incus-mem.sh` launches a plain 2 GiB VM, fills 1.5 GiB of tmpfs in the guest, deletes it, and samples QEMU's host RSS; then it fills the page cache with a 1.5 GiB file and drops the guest's caches. Two runs each, 2026-12-04, same sandbox:

| variant | idle MiB | after the spike MiB | 10 s after free | 30 s | 120 s | cache filled MiB | 30 s after drop_caches |
|---|---|---|---|---|---|---|---|
| stock | 472-473 | 1993-1994 | 1993-1994 | 1993-1994 | 1993-1994 | 2015-2023 | 2015-2023 |
| free page reporting | 379-385 | 1911-1917 | 906-908 | 388-392 | 386-392 | 1953-1958 | 395-401 |

- **With free page reporting the host gets freed memory back within about 30 s**, down to the idle level. Stock never does.
- It also lowers idle RSS by about 90 MiB: memory the guest touched while booting and then freed.
- Page cache counts as used memory to the guest, so it is returned only once the guest drops it (memory pressure, or `drop_caches`).
- How: `raw.qemu.conf` on Incus' own balloon device (Incus 6.0 has no config key for it). The Debian 13 guest kernel supports it (`page_reporting_order` is 9 with it on):

  ```
  [device "qemu_balloon"]
  free-page-reporting = "on"
  ```

- **A restricted project refuses it**: `restricted=true` blocks `raw.qemu.conf` unless the project sets `restricted.virtual-machines.lowlevel=allow`, which also lets its users set any other raw QEMU option. The documented agent setup uses a restricted project, so province cannot set this unconditionally.

Not built yet: a per-host opt-in (for example `free_page_reporting: true` on an Incus host) that adds the key to the VM's config, documented with the project setting it needs. It waits on a decision.

## Small wins

- **Agent polling, 2 s to 250 ms**: within noise (table above); kept, with a quiet probe.
- **1 GiB instead of 2 GiB**: no slower (baseline table), and the guest uses about 300 MiB at idle either way; host RSS at idle differs by about 40 MiB. The real difference is the ceiling: without memory return, a VM's host RSS grows toward its `--ram` and stays. For agent-only site configs, `defaults: { ram: 1024 }` is a good start; give `--ram` more to envs that run Docker stacks.
- **A tofu plugin cache** (`TF_PLUGIN_CACHE_DIR`): `tofu_init` is about 0.55 s with or without it (4 runs each, alternated: 0.53-1.19 s without, 0.54-0.56 s with). Not worth code; set the variable yourself if your tofu downloads providers slowly, since province passes the environment through to tofu.
