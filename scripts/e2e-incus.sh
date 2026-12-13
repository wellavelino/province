#!/usr/bin/env bash
# End-to-end test against a real Incus server through its `local` remote,
# run on the Incus host itself. Needs: go, tofu, incus, jq, curl and
# python3 on PATH, and an Incus the current user can use; for the isolated
# env, Incus 6.0.4+ (6.4+ outside the LTS) with the nftables firewall, and
# for its full lifecycle with --docker, 6.0.6+ (6.19+ outside the LTS).
#
# Two envs, to keep creates few:
#   C: a container on an isolated host (network incusbr0), --protect --ttl 1s,
#      --docker (bootstrap runs one container, so it fails if Docker cannot)
#   V: a VM (--kind vm) on a plain host, --ttl 1s; a container if the
#      server cannot run VMs (no /dev/kvm or no qemu driver)
#   P: a container on an isolated host in its own Incus project (no
#      features.networks). Incus before 6.0.6 (6.22 outside the LTS)
#      cannot start it (lxc/incus#2918), so there the preflight must
#      refuse it; under GitHub Actions the server must have the fix.
#
# Without TS_AUTHKEY it does what needs no tailnet: the plans for both
# (real incus preflight, including the isolated checks, and a real tofu
# plan), env list/show/gc on the planned envs, the --protect refusal, the
# --expose --yes refusal and the busy-lock refusals.
# With TS_AUTHKEY (a tagged Tailscale auth key; TS_TAG names its tag,
# default tag:dev) it also runs the full lifecycle of both (create,
# bootstrap, recipe, show, provision, destroy), the isolation probes from
# inside C (V is the control: same bridge, no ACL), and --ttl with env gc.
# Set TS_API_KEY too so destroy removes the tailnet nodes.
set -euo pipefail
cd "$(git rev-parse --show-toplevel)"

work=$(mktemp -d)
base="ci-${GITHUB_RUN_ID:-$$}-${GITHUB_RUN_ATTEMPT:-0}"
c="$base-c" # isolated ACL names are province-<env>: keep under 55 chars
v="$base-v"
u="$base-u"
w="$base-w" # the untrusted VM created end to end, in its own state dir
p="$base-p" # the isolated container in project $proj
proj="$base-proj"
projmade="" # set once this run created $proj
province="$work/province"
envs=()     # every env this run planned or created, for cleanup
listener="" # pid of the LAN stand-in HTTP server
holder=""   # pid of the flock holding an env's lock
port=8099
tsaddr=""   # a tailnet-range address put on the runner's loopback, if any

cleanup() {
  set +e
  [ -n "$listener" ] && kill "$listener" 2>/dev/null
  [ -n "$holder" ] && kill "$holder" 2>/dev/null
  [ -n "$tsaddr" ] && sudo -n ip addr del "$tsaddr/32" dev lo
  for n in "${envs[@]}"; do
    if [ -d "$work/state/$n" ]; then
      "$province" env protect "$n" --off >/dev/null
      "$province" env destroy "$n" --yes
    fi
    if incus info "local:$n" >/dev/null 2>&1; then
      echo "cleanup: $n still exists, deleting it with incus" >&2
      incus delete --force "local:$n"
    fi
    if incus network acl show "local:province-$n" >/dev/null 2>&1; then
      echo "cleanup: ACL province-$n still exists, deleting it" >&2
      incus network acl delete "local:province-$n"
    fi
  done
  if [ -d "$work/state-u/$w" ]; then
    PROVINCE_CONFIG="$work/untrusted.yaml" "$province" env destroy "$w" --yes
  fi
  if [ -n "$projmade" ]; then
    if incus info --project "$proj" "local:$p" >/dev/null 2>&1; then
      echo "cleanup: $p still exists in project $proj, deleting it with incus" >&2
      incus delete --force --project "$proj" "local:$p"
    fi
    # The loop above could not delete P's ACL while P still used it.
    if incus network acl show "local:province-$p" >/dev/null 2>&1; then
      incus network acl delete "local:province-$p"
    fi
    incus project delete "local:$proj" </dev/null
  fi
  rm -rf "$work"
}
trap cleanup EXIT

step() { printf '\n== %s\n' "$*"; }
skip() { printf 'skipped: %s\n' "$*"; }
fail() {
  echo "e2e-incus: FAIL: $*" >&2
  exit 1
}

# run WANT CMD...: run CMD with its stdout in $out, fail unless it exits WANT.
out="$work/out.json"
run() {
  local want=$1 rc=0
  shift
  "$@" >"$out" || rc=$?
  cat "$out"
  [ "$rc" = "$want" ] || fail "$* exited $rc, want $want"
}

# check FILTER WHAT: fail unless jq FILTER is true on $out.
check() { jq -e "$1" "$out" >/dev/null || fail "$2 (jq: $1)"; }

exists() { incus info "local:$1" >/dev/null 2>&1; }

# probe ENV URL [PROJECT]: exit code of curl in ENV (0 means reached).
probe() {
  local rc=0
  local pflag=()
  [ -n "${3:-}" ] && pflag=(--project "$3")
  timeout 30 incus exec "${pflag[@]}" "local:$1" -- curl -sS --connect-timeout 5 --max-time 10 -o /dev/null "$2" || rc=$?
  echo "$rc"
}

# probe_target ENV IP: probe a host-side target from ENV. When probing the
# host's tailnet-range address from a VM running kernel tailscale0, clear
# tailscaled's local routes and ts-input anti-spoofing rule (as root inside a
# compromised guest could) so the packet actually tests the Incus bridge ACL.
probe_target() {
  local rc=0
  if [ -n "$tsaddr" ] && [ "$2" = "$tsaddr" ] && incus exec "local:$1" -- ip link show tailscale0 >/dev/null 2>&1; then
    incus exec "local:$1" -- systemctl stop tailscaled >/dev/null 2>&1 || true
    incus exec "local:$1" -- tailscaled --cleanup >/dev/null 2>&1 || true
    rc=$(probe "$1" "http://$2:$port/")
    incus exec "local:$1" -- systemctl start tailscaled >/dev/null 2>&1 || true
    echo "$rc"
    return
  fi
  probe "$1" "http://$2:$port/"
}

# acl_project_fix: whether the server looks a bridged NIC's ACLs up in the
# network's project (Incus 6.0.6+ on the LTS, 6.22+ otherwise;
# lxc/incus#2918), as internal/incus's NICACLsUseNetworkProject decides.
acl_project_fix() {
  incus query local:/1.0 | jq -r .environment.server_version | awk -F. '
    $1 !~ /^[0-9]+$/ || $2 !~ /^[0-9]+$/ { exit 1 }
    $1 != 6 { exit !($1 > 6) }
    $2 == 0 { exit !(NF > 2 && $3 ~ /^[0-9]+$/ && $3 >= 6) }
    { exit !($2 >= 22) }'
}

step "build"
go build -o "$province" ./cmd/province
ssh-keygen -q -t ed25519 -N '' -f "$work/id"

cat >"$work/province.yaml" <<YAML
state_dir: $work/state
user: dev
ssh_public_keys: [$work/id.pub]
tailscale: { tag: "${TS_TAG:-tag:dev}", tun: userspace }
defaults: { cpu: 1, ram: 1024, disk: 4, recipe: test }
hosts:
  - { name: local, backend: incus, remote: local }
  - { name: iso, backend: incus, remote: local, network: incusbr0, isolated: true }
  - { name: agent, backend: incus, remote: local, network: incusbr0, isolated: true, untrusted: true, tag: "tag:e2e-untrusted", auth_key_env: TS_AUTHKEY_E2E_UNTRUSTED }
  - { name: isoproj, backend: incus, remote: local, project: $proj, network: incusbr0, isolated: true }
recipes:
  test:
    packages: [jq, curl, ca-certificates]
    run: ['echo "\$P_USER@\$P_HOSTNAME" > /root/recipe-ran']
YAML
export PROVINCE_CONFIG="$work/province.yaml"

# VMs need KVM in the Incus daemon (root); the runner user needs no access.
vkind=lxc
if [ ! -e /dev/kvm ]; then
  skip "VM: /dev/kvm is absent on this machine; V is a container instead"
elif ! incus query local:/1.0 | jq -e '.environment.driver | test("qemu")' >/dev/null; then
  skip "VM: Incus reports no qemu driver ($(incus query local:/1.0 | jq -r .environment.driver)); V is a container instead"
else
  vkind=vm
fi

step "plan C: isolated container, --protect --ttl 1s --docker (real incus preflight, real tofu plan)"
envs+=("$c")
run 0 "$province" env create "$c" --host iso --protect --ttl 1s --docker --json
check '.status == "planned" and .kind == "lxc" and .backend == "incus"' "C plan"
check '.timings_ms.tofu_init >= 0 and .timings_ms.tofu_plan >= 0 and (.timings_ms | has("tofu_apply") | not)' "C plan timings"

step "plan V: --kind vm, --ttl 1s"
envs+=("$v")
run 0 "$province" env create "$v" --host local --kind vm --ttl 1s --json
check '.status == "planned" and .kind == "vm"' "V plan"
if [ "$vkind" = lxc ]; then
  # The kind is recorded with the env: drop the VM plan, plan a container.
  run 0 "$province" env destroy "$v" --yes --json
  run 0 "$province" env create "$v" --host local --kind lxc --ttl 1s --json
fi

step "plan U on the untrusted host: a VM, isolated, ttl capped, its own tag; refusals"
envs+=("$u")
run 0 "$province" env create "$u" --host agent --json
check '.kind == "vm"' "U plan is a VM"
run 0 "$province" env show "$u" --json
check '.untrusted and .isolated and .ttl == "24h0m0s" and .tailscale_tag == "tag:e2e-untrusted"' "U show"
run 2 "$province" env create "$u-lxc" --host agent --kind lxc --json
check '.code == "refused" and (.error | contains("untrusted host agent"))' "--kind lxc on the untrusted host"
[ ! -d "$work/state/$u-lxc" ] || fail "a refused create left state for $u-lxc"
run 2 "$province" env create "$u" --expose 3000 --yes --json
check '.code == "refused" and (.error | contains("untrusted host agent"))' "U --expose"
run 2 "$province" env create "$u" --ttl 48h --json
check '.code == "refused" and (.error | contains("max_ttl"))' "U --ttl 48h"
run 0 "$province" env destroy "$u" --yes --json

step "plan P: isolated container in project $proj (no features.networks)"
# Images come from the default project, so the project holds none and
# deletes without --force.
incus project create "local:$proj" -c features.images=false </dev/null
projmade=1
pfix=""
if acl_project_fix; then
  pfix=1
elif [ -n "${GITHUB_ACTIONS:-}" ]; then
  fail "Incus $(incus query local:/1.0 | jq -r .environment.server_version) lacks the fix for lxc/incus#2918, so P would only prove the refusal"
fi
envs+=("$p")
if [ -n "$pfix" ]; then
  run 0 "$province" env create "$p" --host isoproj --json
  check '.status == "planned" and .kind == "lxc"' "P plan"
  run 0 "$province" env show "$p" --json
  check '.isolated' "P show isolated"
  run 0 "$province" env destroy "$p" --yes --json
else
  run 2 "$province" env create "$p" --host isoproj --json
  check ".code == \"preflight\" and (.error | contains(\"host isoproj\")) and (.error | contains(\"project $proj\")) and (.error | contains(\"6.0.6\"))" "P refused on an Incus without the fix"
  [ ! -d "$work/state/$p" ] || fail "a refused create left state for $p"
fi

step "list and show the planned envs"
"$province" env list
run 0 "$province" env list --json
check '.envs | length == 2' "list has both envs"
check ".envs[] | select(.name == \"$c\") | .isolated and .protected and .ttl == \"1s\" and .live_status == \"not_created\" and (.expired | not)" "C in list"
check ".envs[] | select(.name == \"$v\") | .kind == \"$vkind\" and .ttl == \"1s\" and (.expires_at == null) and (.expired | not)" "V in list"
run 0 "$province" env show "$c" --json
check '.isolated and .protected and .status == "planned"' "C show"

step "env create --expose without --yes: exit 2, nothing recorded"
run 2 "$province" env create "$c" --expose 3000 --json
check '.code == "refused" and (.error | contains("--yes"))' "expose without --yes"
run 0 "$province" env show "$c" --json
check '.expose_port == null' "no expose_port recorded"

step "a held env lock: protect and destroy refuse (exit 2, busy)"
flock -o "$work/state/.locks/$c.lock" sleep 60 &
holder=$!
sleep 1
run 2 "$province" env protect "$c" --off --json
check '.code == "refused" and (.error | contains("is busy"))' "protect on a busy env"
run 2 "$province" env destroy "$c" --yes --json
check '.code == "refused" and (.error | contains("is busy"))' "destroy on a busy env"
kill "$holder"
wait "$holder" 2>/dev/null || true
holder=""
run 0 "$province" env show "$c" --json
check '.protected' "C still protected after the busy refusals"

step "env gc with nothing expired: exit 0, nothing listed"
run 0 "$province" env gc --json
check '.envs == [] and .failed == 0' "gc on planned envs"

if [ -n "${TS_AUTHKEY:-}" ]; then
  step "create C (isolated container): bootstrap, recipe"
  run 0 "$province" env create "$c" --apply --json
  check '.timings_ms.tofu_init >= 0 and .timings_ms.tofu_apply >= 0 and .timings_ms.bootstrap >= 0 and .timings_ms.recipe >= 0' "C apply timings"
  step "create V ($vkind): bootstrap, recipe"
  run 0 "$province" env create "$v" --apply --json
  check ".kind == \"$vkind\" and .timings_ms.prepare >= 0 and .timings_ms.bootstrap >= 0" "V kind and timings after apply"

  for n in "$c" "$v"; do
    step "check the guest $n"
    incus exec "local:$n" -- tailscale ip -4
    incus exec "local:$n" -- dpkg-query -W jq curl
    got=$(incus exec "local:$n" -- cat /root/recipe-ran)
    [ "$got" = "dev@$n" ] || fail "recipe run in $n wrote '$got', want 'dev@$n'"
    run 0 "$province" env show "$n" --json
    check '.live_status == "running" and .status == "bootstrapped"' "$n show"
  done
  [ "$(incus query "local:/1.0/instances/$v" | jq -r .type)" = "$([ "$vkind" = vm ] && echo virtual-machine || echo container)" ] ||
    fail "V is not a $vkind on the server"
  incus network acl show "local:province-$c" >/dev/null || fail "ACL province-$c is missing"
  # The bootstrap ran its Docker check (it skips without docker-init) and left no image.
  incus exec "local:$c" -- test -x /usr/libexec/docker/docker-init || fail "C has no docker-init, so the bootstrap skipped its Docker check"
  images=$(incus exec "local:$c" -- docker images -q) || fail "could not list Docker images in C"
  [ -z "$images" ] || fail "the Docker check left an image in C"
  # No profile on C: a NIC from one would not carry the ACL.
  incus query "local:/1.0/instances/$c" |
    jq -e '.profiles == [] and ([.expanded_devices | to_entries[] | select(.value.type == "nic") | .key] == ["eth0"])' >/dev/null ||
    fail "C has a profile or a NIC other than eth0: $(incus query "local:/1.0/instances/$c" | jq -c '{profiles, expanded_devices}')"
  run 0 "$province" env show "$c" --json
  check '.isolated' "C show isolated"

  step "isolation: C reaches the internet and DNS, not the LAN or a tailnet address on the host; V (no ACL) is the control"
  # A stand-in LAN service on the Incus host, on every address: the
  # runner's primary IPv4 and the bridge gateway, on a non-DNS port.
  mkdir "$work/www" && echo ok >"$work/www/index.html"
  python3 -m http.server "$port" --bind 0.0.0.0 --directory "$work/www" >/dev/null 2>&1 &
  listener=$!
  host_ip=$(ip -4 route get 1.1.1.1 | awk '{for (i = 1; i < NF; i++) if ($i == "src") { print $(i + 1); exit }}')
  gw=$(incus network get local:incusbr0 ipv4.address)
  gw=${gw%/*}
  echo "runner primary IPv4: $host_ip, bridge gateway: $gw"
  targets=("$gw")
  case "$host_ip" in
  10.* | 192.168.* | 172.1[6-9].* | 172.2[0-9].* | 172.3[01].*) targets+=("$host_ip") ;;
  *) skip "probe of $host_ip: not a private address, so not LAN to the ACL" ;;
  esac
  # A stand-in for the Incus host's own tailnet address: on a host that
  # runs Tailscale, a packet to a tailnet address would leave under the
  # host's identity. The runner has no Tailscale, so put a tailnet-range
  # address on its loopback; V reaches it, C and W must not.
  if sudo -n ip addr add 100.127.255.1/32 dev lo 2>/dev/null; then
    tsaddr=100.127.255.1
    targets+=("$tsaddr")
  elif [ -n "${GITHUB_ACTIONS:-}" ]; then
    fail "could not put a tailnet-range address on the runner's loopback, so the tailnet probe would not run"
  else
    skip "probe of a tailnet-range address on the host: no passwordless sudo, or the address is taken"
  fi
  for i in 1 2 3 4 5 6 7 8 9 10; do
    curl -fsS --max-time 2 -o /dev/null "http://$gw:$port/" && break
    [ "$i" = 10 ] && fail "the stand-in LAN service on port $port did not start"
    sleep 1
  done
  for ip in "${targets[@]}"; do
    rc=$(probe_target "$v" "$ip")
    [ "$rc" = 0 ] || fail "control: V could not reach $ip:$port (curl exit $rc), so the probe proves nothing"
    rc=$(probe_target "$c" "$ip")
    case "$rc" in
    7 | 28) echo "ok: C cannot reach $ip:$port (curl exit $rc)" ;;
    0) fail "isolated C reached $ip:$port (LAN or tailnet range)" ;;
    *) fail "probe of $ip:$port from C failed oddly (exit $rc): not a network refusal" ;;
    esac
  done
  echo "ok: C reaches none of the LAN and tailnet-range targets on the host"
  incus exec "local:$c" -- getent ahostsv4 www.debian.org || fail "DNS does not work in C"
  rc=$(probe "$c" "https://www.debian.org/")
  [ "$rc" = 0 ] || fail "C cannot reach https://www.debian.org (curl exit $rc)"
  echo "ok: C resolves names and reaches the internet"

  if [ -n "$pfix" ]; then
    step "create P (isolated container in project $proj): it starts, the ACL holds, destroy removes both"
    run 0 "$province" env create "$p" --host isoproj --apply --json
    check '.status == "bootstrapped"' "P created"
    incus query "local:/1.0/instances/$p?project=$proj" | jq -e '.status == "Running"' >/dev/null || fail "P is not running in project $proj"
    incus network acl show "local:province-$p" >/dev/null || fail "ACL province-$p is missing from the default project"
    rc=$(probe "$p" "http://$gw:$port/" "$proj")
    case "$rc" in
    7 | 28) echo "ok: P cannot reach $gw:$port (curl exit $rc)" ;;
    0) fail "isolated P reached $gw:$port" ;;
    *) fail "probe of $gw:$port from P failed oddly (exit $rc)" ;;
    esac
    rc=$(probe "$p" "https://www.debian.org/" "$proj")
    [ "$rc" = 0 ] || fail "P cannot reach https://www.debian.org (curl exit $rc)"
    run 0 "$province" env destroy "$p" --yes --json
    check '.destroyed' "P destroy"
    if incus info --project "$proj" "local:$p" >/dev/null 2>&1; then fail "P still exists after destroy"; fi
    if incus network acl show "local:province-$p" >/dev/null 2>&1; then fail "ACL province-$p still exists after destroy"; fi
  else
    skip "P end to end: this Incus lacks the fix for lxc/incus#2918"
  fi

  if [ "$vkind" = vm ]; then
    step "untrusted VM W, end to end: an agent-only site config with one untrusted host"
    # Untrusted hosts only, so the site tag (the CI key's tag) is theirs.
    cat >"$work/untrusted.yaml" <<YAML
state_dir: $work/state-u
user: dev
ssh_public_keys: [$work/id.pub]
tailscale: { tag: "${TS_TAG:-tag:dev}", tun: userspace }
defaults: { cpu: 1, ram: 1024, disk: 4 }
hosts:
  - { name: agent, backend: incus, remote: local, network: incusbr0, isolated: true, untrusted: true }
YAML
    envs+=("$w")
    pu() { PROVINCE_CONFIG="$work/untrusted.yaml" "$province" "$@"; }
    run 0 pu env create "$w" --apply --json
    check '.kind == "vm" and .status == "bootstrapped" and .timings_ms.prepare >= 0 and .timings_ms.bootstrap >= 0' "W created as a VM"
    run 0 pu env show "$w" --json
    check ".untrusted and .isolated and .kind == \"vm\" and .ttl == \"24h0m0s\" and .expires_at != null and .tailscale_tag == \"${TS_TAG:-tag:dev}\" and .live_status == \"running\" and .tailscale_device_id != null" "W show"
    [ "$(incus query "local:/1.0/instances/$w" | jq -r .type)" = virtual-machine ] || fail "W is not a VM on the server"
    incus network acl show "local:province-$w" >/dev/null || fail "ACL province-$w is missing"
    incus exec "local:$w" -- tailscale ip -4

    step "W is isolated: no LAN, no tailnet range through the host, internet works"
    # Its own Tailscale still reaches the coordination server (a
    # control-plane check: the CI tag may not see a peer to ping). Closing
    # the tailnet ranges on eth0 leaves tailscaled its public paths.
    incus exec "local:$w" -- tailscale status --json | jq -e '.BackendState == "Running" and .Self.Online' >/dev/null ||
      fail "W's own Tailscale is not connected"
    echo "ok: W's own Tailscale is running and online"
    rc=$(probe "$w" "https://www.debian.org/")
    [ "$rc" = 0 ] || fail "W cannot reach https://www.debian.org (curl exit $rc)"
    for ip in "${targets[@]}"; do
      rc=$(probe_target "$w" "$ip")
      case "$rc" in
      7 | 28) echo "ok: W cannot reach $ip:$port (curl exit $rc)" ;;
      0) fail "untrusted W reached $ip:$port (LAN or tailnet range)" ;;
      *) fail "probe of $ip:$port from W failed oddly (exit $rc)" ;;
      esac
    done

    step "W refuses publishing, protection and a ttl renewal (exit 2), live"
    run 2 pu env expose "$w" --port 3000 --yes --json
    check '.code == "refused" and (.error | contains("untrusted"))' "W expose"
    run 2 pu env protect "$w" --json
    check '.code == "refused" and (.error | contains("cannot be protected"))' "W protect"
    run 2 pu env create "$w" --apply --ttl 1h --json
    check '.code == "refused"' "W create on a bootstrapped env"
    run 0 pu env show "$w" --json
    check '(.protected | not) and .expose_port == null and .ttl == "24h0m0s"' "W unchanged after the refusals"

    step "destroy W: node revoked, running VM force-stopped, VM and ACL gone"
    run 0 pu env destroy "$w" --yes --json
    check '.destroyed and .warnings == [] and (.timings_ms | has("stop"))' "W destroy"
    if incus info "local:$w" >/dev/null 2>&1; then fail "W still exists after destroy"; fi
    if incus network acl show "local:province-$w" >/dev/null 2>&1; then fail "ACL province-$w still exists"; fi
  else
    skip "untrusted VM end to end: no KVM, and untrusted hosts create VMs only"
  fi

  step "provision C again"
  run 0 "$province" env provision "$c" --json

  step "--ttl: both envs have expired (1s), env list says so"
  run 0 "$province" env list --json
  check '[.envs[] | select(.expired and .expires_at != null)] | length == 2' "both envs expired"

  step "env gc without --yes: exit 2, names V, changes nothing"
  run 2 "$province" env gc --json
  check ".code == \"refused\" and (.error | contains(\"$v\")) and (.error | contains(\"skipping protected: $c\"))" "gc dry run"
  exists "$v" || fail "env gc without --yes removed $v"

  step "env gc --yes: destroys V, skips protected C"
  run 0 "$province" env gc --yes --json
  check ".failed == 0 and ([.envs[] | select(.name == \"$v\" and .outcome == \"destroyed\")] | length == 1) and ([.envs[] | select(.name == \"$c\" and .outcome == \"skipped\" and .reason == \"protected\")] | length == 1)" "gc --yes"
  if exists "$v"; then fail "$v still exists after env gc --yes"; fi
  exists "$c" || fail "env gc --yes removed protected $c"
else
  skip "full lifecycle of C and V, isolation probes, --ttl and env gc --yes: no TS_AUTHKEY"
fi

step "--protect: destroy is refused (exit 2) and changes nothing"
run 2 "$province" env destroy "$c" --yes --json
check '.code == "refused" and (.error | contains("protected"))' "protected destroy"
[ -d "$work/state/$c" ] || fail "refused destroy removed $c's state"
if [ -n "${TS_AUTHKEY:-}" ]; then exists "$c" || fail "refused destroy removed $c's guest"; fi

step "env protect --off, then destroy C"
run 0 "$province" env protect "$c" --off --json
check '.protected == false' "protect --off"
run 0 "$province" env destroy "$c" --yes --json
check '.destroyed' "C destroy"
if exists "$c"; then fail "instance $c still exists after destroy"; fi
if incus network acl show "local:province-$c" >/dev/null 2>&1; then fail "ACL province-$c still exists after destroy"; fi

if [ -d "$work/state/$v" ]; then
  step "destroy V (planned only)"
  run 0 "$province" env destroy "$v" --yes --json
fi
run 0 "$province" env list --json
check '.envs == []' "no envs left"
echo "e2e-incus: all steps passed"
