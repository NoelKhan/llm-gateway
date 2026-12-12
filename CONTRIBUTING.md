# Contributing

This project lives in the [Self-made](https://github.com/NoelKhan) monorepo, and this public repository is a copy of one folder. Pull requests are welcome here. Accepted changes are applied upstream in Self-made and synced back, so your commit may show up with a different hash.

Before opening a PR, run `bash ci/run.sh --fast`. It must pass: gofmt, go vet and `go test -race`. Tests must not need a network or a model. Use `internal/fakeollama` for those.
