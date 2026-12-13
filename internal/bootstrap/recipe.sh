#!/usr/bin/env bash
# province recipe. Runs as root inside a bootstrapped guest through the
# backend's exec (`pct exec` or `incus exec`) with `bash -s`; province
# prepends shell-quoted P_* assignments on stdin. Every step is safe to
# re-run, so env provision applies the same recipe again.
# Inputs (newline-separated lists, any may be empty except P_USER):
#   P_USER      the env's sudo user
#   P_HOSTNAME  the env's name
#   P_PACKAGES  apt package names
#   P_TOOLS     mise tools as name@version
#   P_DOTFILES  https git URL cloned into ~/.dotfiles
#   P_RUN_N     number of run commands, each in P_RUN_0, P_RUN_1, ...
export LC_ALL=C.UTF-8 LANG=C.UTF-8
set -euo pipefail
export PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin
export HOME=/root
export DEBIAN_FRONTEND=noninteractive
MISE=/usr/local/bin/mise
BAKED_TOOLS=/var/lib/province/baked-tools
# shellcheck disable=SC2016 # expanded by the user's shell, not here
SHIMS_LINE='export PATH="$HOME/.local/share/mise/shims:$PATH" # province: mise tools'

log() { printf 'province-recipe: %s\n' "$*" >&2; }

# STEP names the step running now. On a failure the last line of stderr
# names it and the exit status; province reads that line (see
# RecipeFailedStep) to say where the recipe stopped.
STEP=inputs
on_exit() {
  local rc=$?
  if [ "$rc" -ne 0 ]; then
    # A newline first: the step's own stderr may not end with one (when it
    # does, the guest output shows a blank line here).
    printf '\n' >&2
    log "failed at $STEP (exit $rc)"
  fi
}
trap on_exit EXIT

check_inputs() {
  : "${P_USER:?}" "${P_HOSTNAME:?}" "${P_RUN_N:?}"
  : "${P_PACKAGES?}" "${P_TOOLS?}" "${P_DOTFILES?}" # may be empty
  if ! id -u "$P_USER" >/dev/null 2>&1; then
    log "user $P_USER does not exist: is the env bootstrapped?"
    return 1
  fi
  USER_HOME=$(getent passwd "$P_USER" | cut -d: -f6)
}

# as_user runs a command as the env's user, in their home, with a login
# environment, so tools land in ~ and not in /root.
as_user() {
  sudo -u "$P_USER" -H env -C "$USER_HOME" "PATH=$USER_HOME/.local/share/mise/shims:$USER_HOME/.local/bin:$PATH" "$@"
}

# apt_install installs packages (one per argument, optionally name=version)
# that are not installed yet, or whose installed version differs from the pin.
apt_install() {
  local -a names=() missing=() extra=()
  local -A status=() version=()
  local p name want pkg st ver
  for p in "$@"; do
    names+=("${p%%=*}")
  done
  while IFS=$'\t' read -r pkg st ver; do
    if [ -n "$pkg" ]; then
      status["$pkg"]="$st"
      version["$pkg"]="$ver"
    fi
  done < <(dpkg-query -W -f='${Package}\t${Status}\t${Version}\n' "${names[@]}" 2>/dev/null || true)
  for p in "$@"; do
    name="${p%%=*}"
    want=""
    if [ "$name" != "$p" ]; then
      want="${p#*=}"
    fi
    if [ "${status[$name]:-}" != "install ok installed" ]; then
      missing+=("$p")
    elif [ -n "$want" ] && [ "${version[$name]:-}" != "$want" ]; then
      missing+=("$p")
      extra=(--allow-downgrades)
    fi
  done
  if [ "${#missing[@]}" -eq 0 ]; then
    return 0
  fi
  log "installing packages: ${missing[*]}"
  apt-get update -q
  apt-get install -y -q "${extra[@]}" "${missing[@]}"
}

install_packages() {
  local -a pkgs=()
  if [ -z "$P_PACKAGES" ]; then
    return 0
  fi
  mapfile -t pkgs <<<"$P_PACKAGES"
  apt_install "${pkgs[@]}"
}

install_tools() {
  local -a tools=()
  local rc="$USER_HOME/.bashrc"
  local want_stamp
  if [ -z "$P_TOOLS" ]; then
    return 0
  fi
  mapfile -t tools <<<"$P_TOOLS"
  want_stamp=$(printf '%s\n%s' "$P_USER" "$P_TOOLS")
  if [ ! -x "$MISE" ]; then
    apt_install curl ca-certificates
    log "installing mise"
    curl -fsSL https://mise.run | MISE_INSTALL_PATH="$MISE" sh
  fi
  # The shims go first in .bashrc, before Debian's "not interactive" early
  # return, so `ssh dev@env 'go test ./...'` finds the tools too.
  touch "$rc"
  chown "$P_USER:$P_USER" "$rc"
  if ! grep -qF "$SHIMS_LINE" "$rc"; then
    printf '%s\n%s\n' "$SHIMS_LINE" "$(cat "$rc")" >"$rc.province"
    chown "$P_USER:$P_USER" "$rc.province"
    mv -f "$rc.province" "$rc"
  fi
  # Skip mise network version resolution and reshim when this exact user +
  # tool list was already baked into the image.
  if [ "$P_HOSTNAME" != province-bake ] && [ -f "$BAKED_TOOLS" ] && [ "$(cat "$BAKED_TOOLS")" = "$want_stamp" ]; then
    return 0
  fi
  log "installing tools: ${tools[*]}"
  as_user env MISE_YES=1 "$MISE" use --global "${tools[@]}"
  as_user "$MISE" reshim
  if [ "$P_HOSTNAME" = province-bake ]; then
    mkdir -p "$(dirname "$BAKED_TOOLS")"
    printf '%s\n' "$want_stamp" >"$BAKED_TOOLS"
  fi
}

install_dotfiles() {
  local dir="$USER_HOME/.dotfiles"
  if [ -z "$P_DOTFILES" ]; then
    return 0
  fi
  apt_install git ca-certificates
  if [ -d "$dir/.git" ]; then
    log "updating dotfiles in $dir"
    as_user git -C "$dir" pull --ff-only
  else
    log "cloning dotfiles into $dir"
    as_user git clone "$P_DOTFILES" "$dir"
  fi
  if [ -f "$dir/install.sh" ]; then
    log "running dotfiles install.sh"
    as_user env -C "$dir" bash ./install.sh
  fi
}

run_commands() {
  local i var
  export P_USER P_HOSTNAME
  for ((i = 0; i < P_RUN_N; i++)); do
    var="P_RUN_$i"
    STEP="run[$i]"
    log "run[$i]: ${!var}"
    bash -euo pipefail -c "${!var}"
  done
}

main() {
  exec 1>&2
  check_inputs
  STEP=packages
  install_packages
  STEP=tools
  install_tools
  STEP=dotfiles
  install_dotfiles
  run_commands
  log "done"
}

main "$@" </dev/null
