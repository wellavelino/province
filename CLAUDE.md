# province: agent instructions

- Work on a feature branch and open a pull request; never commit or push to main (owner decision, 2026-11-13).
- The repo is private now and will go public: never commit site details (IPs, hostnames, device lists, emails) or secrets. Site config and secrets live in each user's own private repo.
- Run `bash .claude/verify.sh` before pushing.
- Never run `province` against real hosts from an agent session unless the owner asks for that run.
