# oxred: notes for agents

Single-package Go command. The module targets Go 1.27.4 and the only external module dependency is `golang.org/x/tools`.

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
