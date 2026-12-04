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

Measured 2026-12-03 and 2026-12-04 on one development machine: Debian 13, nested KVM, 12 vCPUs, 15 GiB RAM; Incus 6.0.4 with nftables inside the throwaway container; `images:debian/13`; 1 vCPU, 8 GiB disk, an untrusted isolated host.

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

Where bootstrap goes on a stock image, from the timestamped log: base packages about 11 s, Tailscale's installer about 11 s, the tailnet join 1-2 s. The guest's own boot (`systemd-analyze`) is 8-12 s of the 12-14 s `prepare`.

1 GiB is no slower than 2 GiB and costs about 40 MiB less host RSS at idle.
