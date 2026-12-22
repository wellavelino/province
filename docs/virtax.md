# virtax hosts

Experimental. Province can create envs as machines on a [virtax](https://docs.virtax.dev) cluster instead of an Incus server. So far these commands have run on one real cluster, a single server with virtax 0.1.16.

## Setup

1. Install `vx` where you run province and point it at the cluster (`VIRTAX_API` and `VIRTAX_API_KEY`, or sign in with `vx`). `vx node list` must answer.
2. Create a network and note its id: `vx network create --name envs`, then `vx network list`. The network needs internet access, because the bootstrap installs packages and joins Tailscale.
3. Add the host to your site config:

   ```yaml
   hosts:
     - { name: vt, backend: virtax, network: net_0123456789ab }
   ```

`image` is an OCI image and defaults to `docker.io/library/debian:13`. It must be Debian or Ubuntu with bash, without an entrypoint of its own. `tag` and `auth_key_env` work as on Incus hosts. Province refuses every other host field, because the field would have no effect.

Then use `env create`, `list`, `show`, `provision` and `destroy` as usual.

## Fork a running env

`province env fork demo demo-2` copies `demo` while it runs, programs and memory included, to a new env `demo-2`. It needs `TS_AUTHKEY`, because the copy joins the tailnet as a machine of its own.

The copy wakes up with `demo`'s Tailscale login. So province starts it with its internet access blocked, removes the login, the SSH host keys and the machine ID, and opens access only once the copy confirms they are gone. If any of that fails, province deletes the copy, or names what it could not delete. `demo` is paused while virtax writes its memory to disk. The first capture of a new env is the slowest: up to 17 s at a time in our tests, on a small VM, and `demo` can be out of reach over Tailscale for longer: 50 s in one run. Later ones paused it for up to 5 s at a time, or about 8 s when programs had just written a lot of memory. If the pause matters, run `env snapshot demo` before anyone uses `demo`; it makes the first fork shorter, as long as little has changed since.

- Anything else in `demo`'s memory and disk is in the copy too, tokens and sessions included. Fork for yourself, not to hand an env to someone else.
- The copy has a new address, so connections that were open in `demo` are dead in the copy.
- The block covers the internet, not the virtax network: until its reset, the copy can reach other machines on that network.
- The copy keeps the size, recipe and ttl of `demo`, and is not protected. The recipe is not run again, except when a copy failed to join the tailnet and you finish it with `env create demo-2 --apply`.

## Snapshot and rollback

`province env snapshot demo` saves the state of a running env, memory included. `province env rollback demo --yes` returns to it, under the same name, tailnet address and SSH host keys. Everything since the snapshot is lost.

A rollback starts a second machine from the snapshot. That machine holds the same Tailscale login as the one it replaces, so it starts with its internet access blocked. Province opens access only once virtax shows that the old machine is off, and then deletes the old one. If the swap fails before that, province deletes the new machine and starts the old one again, from its disk: its programs were stopped. If the cluster stops answering in the middle, the env can stay off: run the same rollback again to finish it, or `env destroy` to remove all of it.

- `env protect` guards against destroy, not against a rollback.
- An env has one snapshot. A new one replaces it, and you can roll back to it more than once.
- The snapshot holds everything that was in the env's memory and disk, tokens included. `env destroy` deletes it.
- Connections that were open are gone after a rollback, and so is anything outside the env that its programs relied on since the snapshot.
- A fork does not get the original's snapshot.

## How it differs from Incus

- Every env is a VM: `--kind lxc` is refused.
- The boot disk has at least 10 GiB. For an image larger than 9 GiB, set `--disk` to at least the image's size plus 1 GiB.
- Tailscale runs in the mode `tailscale.tun` sets, `userspace` unless you change it.
- virtax starts the machine with its own init, not systemd. Province installs `/usr/local/sbin/province-init`, which starts sshd and tailscaled and restarts them if they stop. Their logs are `/var/log/ssh.log` and `/var/log/tailscaled.log`. `systemctl` does not work in the env, so a recipe cannot use it.
- `--docker`, `--expose`, `env expose`, `image bake` and the `isolated` and `untrusted` host settings are not supported. An env can reach whatever its virtax network can reach.

Province labels each machine and its boot disk `province-env=<name>`. It deletes a machine only if both the recorded id and that label match, and deletes only the boot disk with it. If a virtax release does not report labels in `vx machine list --json`, province refuses to destroy or re-run an env, and you remove its machine with `vx`. If a create is cut off, the next `env create` names the machine or disk left behind and stops.

`vx` works on the cluster it is signed in to. Before it creates, lists or deletes envs, province checks that this cluster has the host's network, so an env never looks gone because `vx` is on another cluster.
