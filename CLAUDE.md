# oxred: notes for agents

Single-package Go command. The module targets Go 1.27.4; the external module dependencies are `golang.org/x/tools` (the line mutant operators), `github.com/BurntSushi/toml` (the `.oxred/policy.toml` config), `github.com/bmatcuk/doublestar/v4` (the policy globs) and `go.yaml.in/yaml/v3` (the policy front-matter check).

Useful commands:

```sh
gofmt -l .
go vet ./...
go build ./...
./selftest.sh
```

`./selftest.sh` is the real gate for verdict, adapter, revert, isolation and sandbox behaviour. Run it on macOS for the sandboxed portion of the suite. Keep verdict names, exit codes and JSON fields stable unless the change intentionally updates the contract, the tests and [docs/verdicts.md](docs/verdicts.md) together.

This repository is public. Do not add operator hostnames, account names, personal paths, credentials or customer data to tracked files, test fixtures or commit messages. Test fixtures use invented names and `.invalid` addresses.

Every document is indexed in [docs/INDEX.md](docs/INDEX.md).
