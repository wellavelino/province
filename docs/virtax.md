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

The copy wakes up with `demo`'s Tailscale login. So province starts it with its internet access blocked, removes the login, the SSH host keys and the machine ID, and opens access only once the copy confirms they are gone. If any of that fails, province deletes the copy, or names what it could not delete. `demo` is paused while virtax captures it. The first capture of a new env is the slowest: up to 17 s at a time in our tests, on a small VM, and `demo` can be out of reach over Tailscale for longer: 50 s in one run. Later ones paused it for up to 5 s at a time, or about 8 s when programs had just written a lot of memory. If the pause matters, run `env snapshot demo` before anyone uses `demo`; it makes the first fork shorter, as long as little has changed since.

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

## Copy a group of envs

`province group fork` copies several running envs together, such as an app and its database, so that you can break and repair the copy while the originals keep running:

```sh
province group fork w1 w2 --env app --env db      # two copies, both from the same moment
province group exec w1 db -- psql -U postgres -c 'select 1'
province group tunnel w1 app 8000 --listen 18000  # http://localhost:18000 until Ctrl-C
province group destroy w1 w2 --yes
```

Province pauses all the envs, captures each, and lets them run again. So no copy can hold something in the database that its app had not sent yet. `taken_at` in the JSON is just before the first pause: whatever the envs had finished by then is in every copy. If a step fails, or pausing and capturing take longer than 30 s, or you press Ctrl-C, province lets the envs run again and removes the copies it had begun. If province itself is killed or suspended (Ctrl-Z) during the pause, an env can stay paused: `vx machine resume` with its machine id lets it run on. A killed fork can also leave points named `province-group-<env>`, which hold the envs' memory: `vx point list` shows them, `vx point remove` removes them.

Each copy has a virtax network of its own. Its machines find each other by the names of the envs, `app` and `db` here. The envs have those names on their own network too, if this version of province created them: use the names, not addresses, because every machine in a copy has a new address.

Connections that were open between the machines stay open in each copy, so a transaction that was waiting still waits. Province gives each machine its old address back inside the machine only, and translates the packets of those connections with nftables. The result says how many it kept. If it can't keep them all, for example because one machine lacks `nft`, it warns and keeps none: then those connections hang in that copy until the programs give up on them and connect again.

- Only TCP over IPv4 on the group's own network is kept. Connections over Tailscale, to anything outside the group, or from a container with a network of its own are dead in the copy, and so is one that was still being opened. More than 500 connections in one copy are not kept.
- The machines need `ip` and `nft` before the copy. Envs that this version of province creates have them. In an older env, run `apt-get install iproute2 nftables`.
- A program's own timeouts keep running while the copy starts. One that gives up on an answer after 3 s can do so in a copy that took longer, and then connects again.
- A program in the copy that empties the nftables rules (`nft flush ruleset`) ends the kept connections. A firewall in a machine that lets in only what connection tracking knows (`ct state established`) blocks them, because they are not tracked.

More about the copies:

- A copy keeps the originals' identities: Tailscale login, SSH host keys and machine ID. That is safe only while it has no internet access: two machines online with one Tailscale login break each other. So do not open it with `vx machine egress` yourself. [`group open`](#give-a-copy-full-internet-access) removes the login first.
- Without internet access you cannot install anything in a copy, and it is not on your tailnet. Put the tools you need in the envs first, use `group exec` and `group tunnel`, open a [door](#let-a-copy-reach-the-services-you-choose) to the services it needs, or give it [full internet access](#give-a-copy-full-internet-access).
- A program that keeps its own cache of name lookups may go on using an old address in a copy.
- `group exec` runs as root and ends with the command's exit code, except that 125 becomes 1. It passes stdin on, but gives no terminal; for a shell, use `vx machine exec` with a machine id from `group show`.
- Copies hold everything that was in the envs' memory and disk, tokens included. `group destroy` removes them.
- The envs must be on one host. Each copy takes as much CPU and memory as its originals.
- `group list` and `group show` print what province recorded and do not ask the cluster.
- If a fork is cut off, the copy is listed as not ready: run `group destroy` on it. It names any machine or disk that it does not know for certain to be its own.

### Copy when an alert arrives

A stuck system should be copied while it is stuck, also at night. `province group on-alert` waits for an alert from your monitoring, copies the envs at once and then runs a command of yours:

```sh
(umask 077; openssl rand -hex 32 > alert.token)
province group on-alert w1 w2 --env app --env db --token-file alert.token -- ./look-into-it.sh
```

It listens on `http://127.0.0.1:9099/alert`. `--listen <ip>:<port>` picks another address of this computer, on a private network or your tailnet; public addresses are refused. The token is sent unencrypted, so prefer the tailnet address when the monitoring runs elsewhere. A receiver for Prometheus Alertmanager:

```yaml
receivers:
  - name: province
    webhook_configs:
      - url: http://127.0.0.1:9099/alert
        http_config:
          authorization:
            credentials_file: /etc/alertmanager/province.token
```

Anything else that can send a `POST` with the header `Authorization: Bearer <token>` works too, such as the program itself when it meets an error it can't recover from. `GET /alert` with the same header shows what the last alert set off: `state` is `waiting`, `copying`, `running` (the copies are there and the command runs), `done` or `failed`. A program should wait until it is no longer `copying` before it exits, or its memory is gone. A program inside an env must be able to reach the address: the tailnet policy in the [README](../README.md#tailscale-setup) does not let envs connect to your computer, so it needs a rule of its own there.

- One incident at a time: alerts are ignored while the envs are being copied, while the command runs, and as long as a copy with one of the names exists. After `group destroy`, the next alert makes new copies. After a copy that failed, alerts are ignored for a minute, because each try pauses the envs.
- The command gets the names of the copies in `PROVINCE_COPIES`, split by spaces, and the moment of the copy in `PROVINCE_TAKEN_AT`. It runs as you, on this computer.
- Of the alert, province reads only whether it is resolved, and then ignores it. The alert's text never reaches the command: who can write into an alert could otherwise talk to an AI agent that the command starts.
- Ctrl-C ends the command too, and keeps the copies. During the copying it lets the envs run again and removes what was begun. Nothing starts `on-alert` again after a reboot: use a service manager for that.
- A program that has already crashed has no memory left to copy. For that, keep a [snapshot](#snapshot-and-rollback) of each env.

### Let an agent ask for copies

`province group mcp` is an [MCP](https://modelcontextprotocol.io) server. An AI agent that supports MCP starts it and can then make copies of your running system by itself, for example one for each idea it wants to try:

```sh
claude mcp add shop -- province group mcp --env app --env db --max 3 -- ~/shop/check.sh
```

| Tool | What it does |
|---|---|
| `make_copies` | Copies all the envs, as they are at one moment, one or more times. |
| `list_copies` | Lists its copies and what they can reach. |
| `run` | Runs a command line as root in one machine of a copy, for at most 10 minutes. The agent gets the first and last 10,000 bytes of the output. |
| `check` | Runs your check on a copy. It is there only if you give one after `--`. |
| `throw_away` | Removes copies. |

You set the limits, and the agent cannot change them:

- It copies only the envs you name with `--env`, and has at most `--max` copies at once (3 if you don't say). Each agent you start has its own server with its own limits.
- It reaches only copies it made itself in this session, not the originals and not other people's copies. This holds for these tools: an agent that also has a shell on your computer can do there what you can.
- The originals stand still for a moment for each `make_copies`, so it works at most once a minute. At most 16 commands run at once.
- A copy reaches nothing outside itself, unless you name services with `--door app=wiki.corp.example:443`, repeated for each service, or give all copies [full internet access](#give-a-copy-full-internet-access) with `--internet`. [What to watch out for](#let-a-copy-reach-the-services-you-choose) applies here too.
- When the agent disconnects, its copies are removed. `--keep` leaves them. If `province` itself is killed or the computer goes down, remove them with `province group destroy`.

The check is a command of yours. It runs on your computer, outside the copy, so the agent cannot change it. It gets the copy's name in `PROVINCE_COPY` and the moment of the copy in `PROVINCE_TAKEN_AT`, and exits with 0 if the copy is right. The agent sees what it prints. For example:

```sh
#!/bin/sh
# check.sh: the app answers, and the database takes new orders
province group exec "$PROVINCE_COPY" app -- curl -fsS localhost:8080/health &&
  province group exec "$PROVINCE_COPY" db -- psql -U postgres shop -c 'begin; insert into orders default values; rollback'
```

The agent sees what is in the copies: real data goes to the company that runs the model. What the agent does is on stderr, which most agents keep in a log.

### Let a copy reach the services you choose

Some repairs need something from outside: a package mirror, an internal wiki, a test API. `province group door` connects a machine of a copy to the services you name, and to no others, until Ctrl-C:

```sh
province group door w1 --env app --to wiki.corp.example:443    # one service
province group door w2 --env app --for 30m \
  --to wiki.corp.example:443 --to mirror.corp.example:443 --to logs.corp.example:9200   # as many as it needs
```

The copy still has no network to the outside. Province makes each connection itself, from the computer you run it on, and passes the data on through virtax's channel to the machine. So a service on your tailnet or intranet works in the copy if it works on your computer, under the same name and with its normal TLS certificate, and the copy never joins that network. Province prints each connection with the bytes that went each way:

```
province: w1 app: wiki.corp.example:443: connected
province: w1 app: wiki.corp.example:443: done, 2210 bytes sent, 18342 received
```

To give the copy a stand-in, name both: `--to payments.example.com:80=localhost:9000` sends what the app means for the payment service to a program on your computer. With TLS, the stand-in needs a certificate the app accepts.

**Before you open a door**, remember that a copy is your system waking up in the middle of its work, with its real passwords. As soon as it can reach a service, it may send the emails, payments and jobs that were waiting, and each copy does it again.

- Name only services that are safe to call twice. Use a stand-in or a read-only account for the rest: province sees connections, not what is in them, and does not limit what is sent.
- A service that takes uploads is a way out for the copy's data.
- Do not name a proxy, a VPN or an SSH server: through it, the copy can reach whatever that reaches.
- Only TCP services are possible. Tailscale's own servers are refused, because the copy holds the original's login, and so are the names of the copy's own machines. A door carries at most 64 connections at once.
- The door adds lines to the copy's `/etc/hosts` and removes them when it closes. If province is killed, they can stay, and those names then lead nowhere in that copy. The certificate for services with a [key](#keep-a-services-key-out-of-the-copy) can stay as well. It is of no use to anyone: only that province could sign with it.
- A program that has already looked up the name may need a restart to see the door.

#### Keep a service's key out of the copy

An agent may have to call a service that needs a key. With `--key`, the copy never gets it:

```sh
export WIKI_KEY=...    # on your computer
province group door w1 --env app --to wiki.corp.example:443 --key wiki.corp.example=WIKI_KEY
```

A program in the copy calls `https://wiki.corp.example` with a placeholder, such as `Authorization: Bearer placeholder`. Province replaces it with the real key on the way and prints that it did. For a key that goes into another header, name the header: `--key git.corp.example=GIT_KEY:Private-Token`. `group mcp` takes `--key` too, and tells the agent to send a placeholder.

- **The agent must not be able to read your environment.** With `group mcp`, the variable is in the environment of the MCP server, which the agent's program often starts and configures. An agent that can also run commands on your computer could read it there.
- **It does not hide keys the copy already has.** A copy holds everything the original had in memory and on disk. Give the original a key with few rights, or keep the key out of it and use `--key` only in copies.
- While the door is open, the copy can do everything the key allows. Use one that can do little, such as read only.
- Province puts the key only into the header you name, and sends it only to a server that proves with its certificate that it is that service. A service that repeats its caller's key in an answer still gives it to the copy. `group mcp` shows such a key as `[redacted]`, but that only prevents accidents: an agent can have the answer encoded first.
- For this, Province sees the calls to that service, which it otherwise only passes on. The copy trusts a certificate Province makes for the time the door is open, valid for the services with a key only. That needs the package `ca-certificates` in the env. Programs with their own list of authorities, such as Node.js, Firefox and Python's `requests`, must be told to use the system's: `NODE_EXTRA_CA_CERTS` or `REQUESTS_CA_BUNDLE=/etc/ssl/certs/ca-certificates.crt`.
- Only HTTPS with HTTP/1.1 works. A key in the address of a call is not replaced, and neither is a signature made with a key, as Amazon's services use. A parameter in the address with a `;` or a wrong `%` is dropped.

### Give a copy full internet access

If a list of services is not enough, for example because an agent must install packages or search the web:

```sh
province group open w1
```

Province first removes the original's Tailscale login, SSH host keys and machine ID from every machine of the copy. Only when all of them have confirmed it does it open the internet for them. If one doesn't, none is opened. It cannot be closed again: throw the copy away when you are done.

- Everything that was waiting in the copy can now go out: emails, payments, jobs. The passwords in it are the real ones, and so is every service they open. Prefer a list of services where it will do.
- The copy is not on your tailnet. Use a door for services there. Open the copy first and then the door: `group open` ends a door that is open already.
- `group show` says what Province did. It does not see a change you make with `vx machine egress`.
- Open a copy before you let an AI agent or anyone else work in it. The confirmation comes from the machine itself, and someone who was root there could have kept the login.
- `tailscale` and `sshd` are stopped in the copy. Use `group exec` or `group tunnel` to get in.
- With `group mcp`, only you can switch this on, with `--internet`. The agent has no tool for it.

### How fast it is

Both machines of the [demo](../demo/broken-datacenter/README.md) copied while the healthy shop took orders, on a cloud server with 16 vCPUs and 64 GB. The first number is the median of one round of five runs, the second that of another round:

| Copies at once | All copies answer after | The originals stand still for |
|---|---|---|
| 1 | 0.52 and 0.54 s | 0.08 and 0.08 s |
| 2 | 0.75 and 0.65 s | 0.09 and 0.08 s |
| 4 | 0.88 and 0.93 s | 0.07 and 0.08 s |
| 8 | 1.69 and 1.71 s | 0.08 and 0.08 s |

With one copy, about 0.13 s of the 0.5 s is Province's own work and the rest is virtax's. The medians hide one thing: every seventh time the same machines were copied, the originals stood still for about 9 s, all of it inside `vx machine pause` of virtax 0.1.16. That happened in 11 of 80 runs, with an older Province too. These rounds were run before Province kept connections open, which adds up to three short commands in each machine at the end. In the first runs with it, on a server with 4 vCPUs and new envs, one copy took 12 s, most of it virtax saving the memory, the next four took 3.6 s, and the originals stood still for 0.2 to 0.5 s. On another such server, two copies took 12.9 s the first time and 2.2 s the next.

### Measure it

[scripts/virtax-lab/bench.py](../scripts/virtax-lab/bench.py) copies envs of yours again and again and prints how long each step took, and how much of that was virtax's work and how much Province's own. The envs stand still for a moment in every run.

```sh
scripts/virtax-lab/bench.py --env app --env db --copies 1,2,4 --runs 5 --out bench.json
```

It prints medians, so look at `paused_ms` of the single runs in `bench.json` too. With virtax 0.1.16, every seventh time the same machines were copied, they paused for about 9 s instead of 0.08 s. `vx` alone showed the same: after seven captures, the next pause took 2.8 s instead of 0.02 s. An alert or an agent can hit that moment too.

## What has been tested

The commands that copy, repair, check, open and roll back in the README's hackathon part ran on virtax 0.1.16 with real Tailscale. Things we saw that you should know:

- Kept connections, once with one copy and once with four: Province kept both connections in every copy, the shop's own and one that the test had opened, and 200 of 200 new connections worked in each. In the single copy the test's transaction, open halfway at the copy, went on. Starting four copies took longer than the shop's 3 s limit on a write, so in three of them the shop dropped its connection and opened a new one. `transaction.sh` ran twice, with the same result.
- Four machines (app, database, Redis, worker), one run of [scripts/virtax-lab/four.sh](../scripts/virtax-lab/four.sh) on a server with 4 vCPUs: orders were flowing, and hundreds of them were only in Redis's memory: 374 just before the copying, 436 and 497 at the first look into the two copies. In both copies the programs went on over the three connections they had, and all confirmed orders ended up in the database (1309 and 1532, none lost). The originals lost none either. In a third copy Redis was restarted on purpose, and the check found the 498 orders that this lost. Making the first two copies of the new machines took 20.6 s, the third copy later 1.9 s. In a separate copying the originals stood still for about 0.3 to 0.4 s. Ten more runs later that day passed too: none of the 27,744 confirmed orders counted in their twenty normal copies was lost, all three connections were kept in all thirty copies, and each restart of Redis lost 498 to 500 orders. One of the copies for the Redis restart took 18.8 s instead of about 1.9 s; we don't know why. These were small programs with little data, so the test says nothing about a Redis cluster.
- A large database, one run of [scripts/virtax-lab/bigdb.sh](../scripts/virtax-lab/bigdb.sh) on a server with 4 vCPUs. `pgbench` made 100 transactions a second while the app and its database (2 GB of memory) were copied three times with 23 MB of data and three times with 5,092 MB:

  | Copy | 23 MB: ready after | 5,092 MB: ready after | 23 MB: originals stood still | 5,092 MB: originals stood still |
  |---|---|---|---|---|
  | first | 14.5 s | 14.4 s | 0.65 s | 2.57 s |
  | second | 1.7 s | 1.9 s | 0.18 s | 0.23 s |
  | third | 1.4 s | 1.4 s | 0.16 s | 0.17 s |

  The first copy was slow both times: once the machines were new, once the data had just been loaded. With the third copy running, some 3 GB more storage was in use than before the copies, with either size. In every copy the balances added up, and `pgbench` went on over the same four connections. Reading all data of the last large copy took 22 s. Hundreds of gigabytes and heavier writing are not tested.
- The longer the shop is stuck, the more a restart loses: 116 of 483 orders in the run in the video, 746 of 843 in an earlier one. Whenever they were tried, the referee rejected the restart of the shop and accepted the restart of the database.
- The agents repaired their copies in all six runs we did. Six runs don't show that an agent always gets it right, and the referee is there for when it doesn't.
- In a nested test VM with 4 vCPUs and 4 GB copying was slower: two copies of both machines took 31 to 95 s, and four at once failed because one copy did not answer within 2 minutes. Province removed them, and the originals ran on.
- In the run in the video, `group on-alert` ran on the server and the repairs ran on a second computer, so that no Claude login had to be on the server. A small wrapper passed the names of the copies on. Everything on one computer ran only in that small VM, with scripted repairs.
- `--key` ran only in that small VM, with a made-up key and one test service.
- `group on-alert` in that VM: the alert went out 6 s after the break, and copies, repairs and verdicts followed without anyone typing. Making two copies took 140 s there. The originals stood still for 0.6 s, but the shop missed 8 health checks while the copies were made.
- In that VM, the first capture of a single env paused it for up to 17 s at a time, and once it did not answer over Tailscale for 50 s. Later captures paused it for up to 8 s. Rollbacks took 9 to 17 s.

## How it differs from Incus

- Every env is a VM: `--kind lxc` is refused.
- The boot disk has at least 10 GiB. For an image larger than 9 GiB, set `--disk` to at least the image's size plus 1 GiB.
- Tailscale runs in the mode `tailscale.tun` sets, `userspace` unless you change it.
- virtax starts the machine with its own init, not systemd. Province installs `/usr/local/sbin/province-init`, which starts sshd and tailscaled and restarts them if they stop. Their logs are `/var/log/ssh.log` and `/var/log/tailscaled.log`. `systemctl` does not work in the env, so a recipe cannot use it.
- `--docker`, `--expose`, `env expose`, `image bake` and the `isolated` and `untrusted` host settings are not supported. An env can reach whatever its virtax network can reach.

Province labels each machine and its boot disk `province-env=<name>`, or `province-env=<copy>.<env>` in a group copy, whose machines it deletes by the ids it recorded. It deletes an env's machine only if both the recorded id and that label match, and deletes only the boot disk with it. If a virtax release does not report labels in `vx machine list --json`, province refuses to destroy or re-run an env, and you remove its machine with `vx`. If a create is cut off, the next `env create` names the machine or disk left behind and stops.

`vx` works on the cluster it is signed in to. Before it creates, lists or deletes envs, province checks that this cluster has the host's network, so an env never looks gone because `vx` is on another cluster.
