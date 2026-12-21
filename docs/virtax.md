# virtax hosts

Experimental. Province can create envs as machines on a [virtax](https://docs.virtax.dev) cluster instead of an Incus server. So far this has been tested only against a stand-in for `vx`, not on a real cluster.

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

## How it differs from Incus

- Every env is a VM: `--kind lxc` is refused.
- The boot disk has at least 10 GiB. For an image larger than 9 GiB, set `--disk` to at least the image's size plus 1 GiB.
- Tailscale runs in the mode `tailscale.tun` sets, `userspace` unless you change it.
- virtax starts the machine with its own init, not systemd. Province installs `/usr/local/sbin/province-init`, which starts sshd and tailscaled and restarts them if they stop. Their logs are `/var/log/ssh.log` and `/var/log/tailscaled.log`. `systemctl` does not work in the env, so a recipe cannot use it.
- `--docker`, `--expose`, `env expose`, `image bake` and the `isolated` and `untrusted` host settings are not supported. An env can reach whatever its virtax network can reach.

Province labels each machine and its boot disk `province-env=<name>`. It deletes a machine only if both the recorded id and that label match, and deletes only the boot disk with it. If a virtax release does not report labels in `vx machine list --json`, province refuses to destroy or re-run an env, and you remove its machine with `vx`. If a create is cut off, the next `env create` names the machine or disk left behind and stops.

`vx` works on the cluster it is signed in to. Before it creates, lists or deletes envs, province checks that this cluster has the host's network, so an env never looks gone because `vx` is on another cluster.
