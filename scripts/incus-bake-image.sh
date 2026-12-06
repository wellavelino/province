#!/usr/bin/env bash
# Bakes a local Incus VM image with what province's bootstrap installs
# (base packages, locales, Tailscale, optionally Docker), so a guest from
# it skips those steps. Point a host's `image:` at the alias.
#
#   incus-bake-image.sh [--remote local] [--project P] [--alias A]
#                       [--base images:debian/13] [--docker]
#                       [--locales "en_US.UTF-8 ..."]
#                       [--packages "rsync git ..."]
#                       [--disk GiB] [--print-payload]
#
# It launches a builder VM, runs the real bootstrap script's install
# functions in it (no auth key, no user, no tailnet join), seals it (no
# SSH host keys, empty machine-id, no Tailscale state, no apt lists),
# publishes it as --alias (replacing an image with that alias) and
# deletes the builder. Tailscale is set up for userspace networking, the
# only mode province allows in a VM.
# --disk (GiB, default 4) is the image's disk size: an env from it needs
# at least that much --disk, so keep it small; the guest grows into a
# larger disk at boot.
# With --docker, Docker is installed but disabled: bootstrap enables it
# for envs created with --docker, so the others do not run it.
#
# --locales (default en_US.UTF-8, guest_locales' default) lists the
# locales to generate in the image, space-separated; match your site's
# guest_locales, or bootstrap generates the missing ones. --locales ""
# bakes none.
#
# --packages lists extra Debian packages to install, space-separated:
# bake in a recipe's `packages` (an agent host's rsync and git, say) so
# bootstrap finds them installed instead of running apt for every env.
# Names only: a version pin (name=1.2-3) is refused. Leave a package the
# recipe pins out of --packages altogether: the recipe skips a package
# once any version is installed, so baking the bare name would keep the
# pinned version from ever being installed.
#
# The image is a cache, not a source of truth: bootstrap still runs and
# installs anything missing. It does not update itself the way images:
# does, so rebake it regularly for security updates.
# --print-payload prints the script the builder runs, and exits.
set -euo pipefail

remote=local project="" alias=province/debian-13 base=images:debian/13
docker=0 locales=en_US.UTF-8 packages="" disk=4 print=0
here=$(cd "$(dirname "$0")" && pwd)
src="$here/../internal/bootstrap/bootstrap.sh"

die() {
  echo "incus-bake-image: $*" >&2
  exit 2
}

while [ $# -gt 0 ]; do
  case "$1" in
  --remote) remote=$2; shift 2 ;;
  --project) project=$2; shift 2 ;;
  --alias) alias=$2; shift 2 ;;
  --base) base=$2; shift 2 ;;
  --docker) docker=1; shift ;;
  --locales) locales=$2; shift 2 ;;
  --packages) packages=$2; shift 2 ;;
  --disk) disk=$2; shift 2 ;;
  --print-payload) print=1; shift ;;
  -h | --help) sed -n '2,/^set -euo/p' "$0" | sed '$d; s/^# \{0,1\}//'; exit 0 ;;
  *) die "unknown argument: $1" ;;
  esac
done

# One array, split on blanks only and never glob-expanded; the payload is
# built from the checked names, never from the raw string.
read -r -a pkgs <<<"${packages//$'\n'/ }"
for pkg in ${pkgs[@]+"${pkgs[@]}"}; do
  [[ $pkg =~ ^[a-z0-9][a-z0-9.+-]+$ ]] || die "--packages: $pkg is not a package name"
done

payload() {
  local script mainline='main "$@" </dev/null'
  script=$(cat "$src")
  [ "${script##*$'\n'}" = "$mainline" ] || die "$src no longer ends with its main line"
  printf '%s\n' "${script%"$mainline"}"
  echo "# province bake steps"
  echo 'P_TUN=userspace'
  printf 'P_LOCALES=%q\n' "$(tr ' ' '\n' <<<"$locales" | sed '/^$/d')"
  # The steps run in a function with stdin closed: a step that read stdin
  # would otherwise eat the rest of this payload, the seal included.
  echo "bake() {"
  cat <<'STEPS'
wait_network
install_base
setup_locales
install_tailscale
STEPS
  if [ "${#pkgs[@]}" -gt 0 ]; then
    echo "apt_install ${pkgs[*]}"
  fi
  if [ "$docker" = 1 ]; then
    cat <<'STEPS'
docker_package
systemctl disable --now docker.service docker.socket containerd.service
STEPS
  fi
  cat <<'STEPS'
if tailscale ip -4 >/dev/null 2>&1; then
  log "the builder is on the tailnet: refusing to seal the image"
  exit 1
fi
log "sealing the image"
systemctl stop tailscaled
rm -rf /var/lib/tailscale/*
apt-get clean
rm -rf /var/lib/apt/lists/*
rm -f /etc/ssh/ssh_host_*
: >/etc/machine-id
rm -f /var/lib/dbus/machine-id
journalctl --rotate >/dev/null 2>&1 || true
journalctl --vacuum-time=1s >/dev/null 2>&1 || true
fstrim -a >/dev/null 2>&1 || true
sync
STEPS
  echo "}"
  echo "bake </dev/null"
}

if [ "$print" = 1 ]; then
  payload
  exit 0
fi

command -v incus >/dev/null || die "incus is not on PATH"
builder="province-bake-$$"
p=()
[ -n "$project" ] && p=(--project "$project")

cleanup() {
  set +e
  if incus info "$remote:$builder" ${p[@]+"${p[@]}"} >/dev/null 2>&1; then
    incus delete --force "$remote:$builder" ${p[@]+"${p[@]}"}
  fi
}
trap cleanup EXIT

launch=(launch "$base" "$remote:$builder" --vm ${p[@]+"${p[@]}"} -c limits.cpu=2 -c limits.memory=2GiB)
launch+=(-d "root,size=${disk}GiB")
echo "incus-bake-image: launching $builder from $base" >&2
incus "${launch[@]}" -q
for i in $(seq 120); do
  incus exec "$remote:$builder" ${p[@]+"${p[@]}"} -- true >/dev/null 2>&1 && break
  [ "$i" = 120 ] && die "the builder's agent did not answer in 120 s"
  sleep 1
done
payload | incus exec "$remote:$builder" ${p[@]+"${p[@]}"} -- bash -s
incus stop "$remote:$builder" ${p[@]+"${p[@]}"}
echo "incus-bake-image: publishing $remote:$alias" >&2
incus publish "$remote:$builder" "$remote:" ${p[@]+"${p[@]}"} --alias "$alias" --reuse -q
incus image info "$remote:$alias" ${p[@]+"${p[@]}"} | awk '/^Fingerprint|^Size/'
