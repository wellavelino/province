#!/usr/bin/env bash
# Bakes a local Incus VM image with what province's bootstrap installs
# (base packages, locales, Tailscale, optionally Docker) and, with
# --recipe, a site recipe's packages and mise tools, so a guest from it
# skips those steps. Point a host's `image:` at the alias.
#
#   incus-bake-image.sh [--remote local] [--project P] [--alias A]
#                       [--base images:debian/13] [--docker]
#                       [--locales "en_US.UTF-8 ..."]
#                       [--packages "rsync git ..."]
#                       [--recipe NAME [--config FILE]]
#                       [--script FILE [--input FILE]...]
#                       [--disk GiB] [--print-payload]
#
# NO SECRETS IN AN IMAGE. An image is shared: every env created from it,
# on any host that uses the alias, gets a copy of everything the bake
# wrote. Never put a token, an auth key, a private key or registry
# credentials (.npmrc, .netrc) into the bake, not even to delete them
# afterwards: a deleted file can survive in the image's blocks.
#
# It launches a builder VM and runs, each as its own `incus exec bash -s`:
#   1. install: the real bootstrap script's install functions (no auth
#      key, no user, no tailnet join);
#   2. recipe (--recipe): the recipe's packages and tools, through the
#      real recipe script, for the site's user, created bare (no SSH key,
#      no sudo; bootstrap adds those at create);
#   3. script (--script): your hook, as root;
#   4. boot-cpus: the image boots on CPU 0 alone and brings the other
#      vCPUs online once the incus agent is up (a VM with more vCPUs
#      boots much slower on a nested-KVM host);
#   5. seal: no SSH host keys (a oneshot unit makes each guest its own at
#      first boot, before ssh starts), empty machine-id, no Tailscale
#      state, no apt lists.
# It then publishes the builder as --alias (replacing an image with that
# alias) and deletes it. A failed phase publishes nothing, so the old
# image stays. Tailscale is set up for userspace networking, the only
# mode province allows in a VM.
# --disk (GiB, default 4) is the image's disk size: an env from it needs
# at least that much --disk, so keep it small; the guest grows into a
# larger disk at boot. Raise it for a recipe or a warm cache.
# With --docker, Docker is installed but disabled: bootstrap enables it
# for envs created with --docker, so the others do not run it.
#
# --locales (default en_US.UTF-8, guest_locales' default) lists the
# locales to generate in the image, space-separated; match your site's
# guest_locales, or bootstrap generates the missing ones. --locales ""
# bakes none.
#
# --packages lists extra Debian packages to install, space-separated.
# Names only: a version pin (name=1.2-3) is refused. Leave a package the
# recipe pins out of --packages altogether: the recipe skips a package
# once any version is installed, so baking the bare name would keep the
# pinned version from ever being installed. --recipe handles pins.
#
# --recipe NAME bakes the site recipe's packages (pins included) and mise
# tools, includes merged, as `province recipe bake-vars NAME` prints them
# ($PROVINCE, default province on PATH; --config FILE is passed to it).
# Never its dotfiles or run commands. The tools belong to the site's
# `user:`; an env with another user installs them again.
#
# --script FILE is a hook that warms caches (pnpm fetch, go mod download).
# It is copied with each --input FILE (a lockfile, say) to
# /run/province-bake (tmpfs, not the image disk) and runs as root from
# there with stdin closed, P_USER set to the site's user with --recipe.
# Whatever it leaves on disk is in every env: download only, never run
# project code or install scripts, and see "NO SECRETS" above.
#
# The image is a cache, not a source of truth: bootstrap and the recipe
# still run at create and install anything missing, so a stale image
# costs time, not correctness. It does not update itself the way images:
# does, so rebake it regularly for security updates.
# --print-payload prints the scripts the builder runs, and exits.
set -euo pipefail

remote=local project="" alias=province/debian-13 base=images:debian/13
docker=0 locales=en_US.UTF-8 packages="" disk=4 print=0
recipe="" config="" script="" inputs=()
here=$(cd "$(dirname "$0")" && pwd)
src="$here/../internal/bootstrap/bootstrap.sh"
recipe_src="$here/../internal/bootstrap/recipe.sh"
boot_cpus_src="$here/../internal/bake/boot-cpus.sh"
province=${PROVINCE:-province}
hookdir=/run/province-bake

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
  --recipe) recipe=$2; shift 2 ;;
  --config) config=$2; shift 2 ;;
  --script) script=$2; shift 2 ;;
  --input) inputs+=("$2"); shift 2 ;;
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

# Every refusal happens here, in this shell and before anything is
# launched: a die in a pipe or a $(...) would only leave that subshell.
[ -z "$config" ] || [ -n "$recipe" ] || die "--config is only for --recipe"
mainline='main "$@" </dev/null'
boot=$(cat "$src") || die "$src is missing"
[ "${boot##*$'\n'}" = "$mainline" ] || die "$src no longer ends with its main line"
[ -f "$boot_cpus_src" ] || die "$boot_cpus_src is missing"
vars=""
if [ -n "$recipe" ]; then
  [ -f "$recipe_src" ] || die "$recipe_src is missing"
  cfg=()
  [ -n "$config" ] && cfg=(--config "$config")
  vars=$("$province" ${cfg[@]+"${cfg[@]}"} recipe bake-vars "$recipe") ||
    die "recipe $recipe: $province recipe bake-vars failed"
  vars+=$'\n'
fi
# files: each file copied into the builder, and its name there; the hook
# is always "script".
files=() names=()
if [ -n "$script" ]; then
  [ -f "$script" ] || die "--script: $script is not a file"
  files+=("$script") names+=(script)
fi
for f in ${inputs[@]+"${inputs[@]}"}; do
  [ -n "$script" ] || die "--input is only for --script"
  [ -f "$f" ] || die "--input: $f is not a file"
  name=$(basename -- "$f")
  [[ $name =~ ^[A-Za-z0-9._-]+$ ]] || die "--input: $name is not a plain file name"
  for n in "${names[@]}"; do
    [ "$n" != "$name" ] || die "--input: two files would be named $name in $hookdir"
  done
  files+=("$f") names+=("$name")
done

install_payload() {
  echo "# province bake: install"
  printf '%s\n' "${boot%"$mainline"}"
  echo "# province bake steps"
  echo 'P_TUN=device'
  printf 'P_LOCALES=%q\n' "$(tr ' ' '\n' <<<"$locales" | sed '/^$/d')"
  # The steps run in a function with stdin closed: a step that read stdin
  # would otherwise eat the rest of this payload.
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
  echo "}"
  echo "bake </dev/null"
}

# recipe_payload runs the unchanged recipe script with the bake-time
# variables (no dotfiles, no run commands) for a bare user: no key, no
# sudo. Bootstrap's setup_user adds those to the existing user at create.
recipe_payload() {
  echo "# province bake: recipe"
  printf '%s' "$vars"
  # shellcheck disable=SC2016 # expanded in the builder
  echo 'id -u "$P_USER" >/dev/null 2>&1 || /usr/sbin/useradd -m -s /bin/bash "$P_USER" </dev/null || exit 1'
  cat "$recipe_src"
}

# script_payload runs the hook from its tmpfs directory, as root, with
# stdin closed.
script_payload() {
  echo "# province bake: script"
  echo "set -euo pipefail"
  echo "export PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin HOME=/root DEBIAN_FRONTEND=noninteractive"
  if [ -n "$vars" ]; then
    printf '%s' "$vars"
    echo "export P_USER P_HOSTNAME"
  fi
  echo "cd $hookdir"
  echo "bash -euo pipefail ./script </dev/null"
}

# boot_cpus_payload: the image boots on CPU 0 alone and brings its other
# vCPUs online once the incus agent is up (see the file).
boot_cpus_payload() {
  cat "$boot_cpus_src"
}

seal_payload() {
  echo "# province bake: seal"
  echo "set -euo pipefail"
  cat <<'STEPS'
export PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin
log() { printf 'province-bake: %s\n' "$*" >&2; }
seal() {
STEPS
  cat <<STEPS
if tailscale ip -4 >/dev/null 2>&1; then
  log "the builder is on the tailnet: refusing to seal the image"
  exit 1
fi
log "sealing the image"
systemctl stop tailscaled
rm -rf /var/lib/tailscale/*
rm -rf $hookdir
apt-get clean
rm -rf /var/lib/apt/lists/*
rm -f /etc/ssh/ssh_host_*
cat >/etc/systemd/system/province-ssh-hostkeys.service <<'UNIT'
[Unit]
Description=Generate this machine's SSH host keys before ssh starts
ConditionPathExists=!/etc/ssh/ssh_host_ed25519_key
Before=ssh.service sshd@.service

[Service]
Type=oneshot
RemainAfterExit=yes
ExecStart=/usr/bin/ssh-keygen -t ed25519 -f /etc/ssh/ssh_host_ed25519_key -N ""

[Install]
WantedBy=ssh.service ssh.socket
UNIT
systemctl enable province-ssh-hostkeys.service
systemctl disable --now systemd-networkd-wait-online.service apt-daily.timer apt-daily-upgrade.timer man-db.timer e2scrub_all.timer >/dev/null 2>&1 || true
: >/etc/machine-id
rm -f /var/lib/dbus/machine-id
journalctl --rotate >/dev/null 2>&1 || true
journalctl --vacuum-time=1s >/dev/null 2>&1 || true
fstrim -a >/dev/null 2>&1 || true
sync
df -h / >&2
STEPS
  echo "}"
  echo "seal </dev/null"
}

if [ "$print" = 1 ]; then
  install_payload
  if [ -n "$recipe" ]; then
    recipe_payload
  fi
  if [ -n "$script" ]; then
    echo "# copied to $hookdir: ${names[*]}"
    script_payload
  fi
  boot_cpus_payload
  seal_payload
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

# run_in runs bash -s in the builder with stdin from the pipe.
run_in() {
  incus exec "$remote:$builder" ${p[@]+"${p[@]}"} -- bash -s
}

launch=(launch "$base" "$remote:$builder" --vm ${p[@]+"${p[@]}"} -c limits.cpu=2 -c limits.memory=2GiB)
launch+=(-d "root,size=${disk}GiB")
echo "incus-bake-image: launching $builder from $base" >&2
incus "${launch[@]}" -q
for i in $(seq 120); do
  incus exec "$remote:$builder" ${p[@]+"${p[@]}"} -- true >/dev/null 2>&1 && break
  [ "$i" = 120 ] && die "the builder's agent did not answer in 120 s"
  sleep 1
done
echo "incus-bake-image: install" >&2
install_payload | run_in
if [ -n "$recipe" ]; then
  echo "incus-bake-image: recipe $recipe" >&2
  recipe_payload | run_in
fi
if [ -n "$script" ]; then
  for i in "${!files[@]}"; do
    # shellcheck disable=SC2016 # $1 is expanded by the builder's sh
    incus exec "$remote:$builder" ${p[@]+"${p[@]}"} -- \
      sh -c 'umask 077; mkdir -p '"$hookdir"' && cat >"'"$hookdir"'/$1"' sh "${names[$i]}" <"${files[$i]}"
  done
  echo "incus-bake-image: script $script" >&2
  script_payload | run_in
fi
echo "incus-bake-image: boot-cpus" >&2
boot_cpus_payload | run_in
echo "incus-bake-image: seal" >&2
seal_payload | run_in
incus stop "$remote:$builder" ${p[@]+"${p[@]}"}
echo "incus-bake-image: publishing $remote:$alias" >&2
# Uncompressed: each create unpacks the image, faster without compression.
incus publish "$remote:$builder" "$remote:" ${p[@]+"${p[@]}"} --alias "$alias" --reuse --compression none -q
incus image info "$remote:$alias" ${p[@]+"${p[@]}"} | awk '/^Fingerprint|^Size/'
