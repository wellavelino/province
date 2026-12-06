# Contributing

- **Build and test:** `bash .claude/verify.sh` runs the static checks and unit tests (gofmt, vet, `go mod tidy -diff`, build, race tests, shellcheck, and staticcheck and govulncheck when installed). It needs Go, bash, jq and shellcheck ([Development](README.md#development) lists them, with install commands); install staticcheck and govulncheck too, or CI may fail where your local run passed. It must pass before you open a pull request. Unit tests use fakes only; [Development](README.md#development) covers the tests against real systems.
- **The rule:** province creates an env, connects it to your tailnet and configures it with a recipe; a feature has to fit one of those three, stay small and work the same on every backend. See [docs/todo.md](docs/todo.md#the-rule-every-item-is-held-to).
- **Pull requests only,** small and about one thing. Nothing is pushed to `main` directly.
- **Never commit site config or secrets:** no real hostnames, IP addresses, tailnet names, emails, auth keys or API tokens, in code, tests, docs or commit messages. Use `example` names and synthetic values.

Security issues go through [SECURITY.md](SECURITY.md), not public issues.
