# go-get-a-job

A small, self-hosted job watcher written in Go. It polls the career pages of
companies you care about directly through their Applicant Tracking System
(Greenhouse, Lever, Ashby, SmartRecruiters, Personio, Recruitee, Teamtailor,
Workable, Workday, SAP), filters new postings with a keyword pass and an AI
relevance score, and pushes the good matches to your phone via
[ntfy](https://ntfy.sh).

It is built to run as a Kubernetes CronJob, but it is just a single binary and
a YAML config file, so you can run it anywhere.

Read more about the project in this [blog post](https://erik-schuetze.dev/blog/go-get-a-job/).

## How it works

```
ATS boards -> keyword filter -> AI scorer -> SQLite -> ntfy
```

1. Fetch every open posting from each configured company's job board.
2. Drop postings that match none of your keywords.
3. Score the rest against your free-text profile with an OpenAI-compatible
   model (DeepSeek by default).
4. Store what was seen in SQLite so postings are not scored or announced twice.
5. Send a notification for every match above your score threshold.

## Getting started

You need Go (see `go.mod`) and a config file. `config/config.example.yaml` is
fully commented and is a good starting point:

```shell
cp config/config.example.yaml config.yaml
$EDITOR config.yaml
```

Set `DEEPSEEK_API_KEY` (and `NTFY_TOKEN` if your ntfy topic needs auth) in your
environment, then run it:

```shell
make build
./bin/go-get-a-job -config config.yaml
```

Useful flags:

| Flag | Meaning |
|---|---|
| `-config` | Path to the YAML config (default `config.yaml`). |
| `-log-level` | `debug`, `info`, `warn` or `error`. |
| `-validate` | Check every configured job board and exit; no AI calls, no notifications. |
| `-rescore` | Re-judge every fetched posting against the current config. |

To check that a board works before adding it:

```shell
./bin/go-get-a-job -config config.yaml -validate
```

## Configuration

Everything lives in one YAML file: sources, keywords, locations, AI settings,
notification settings, and storage. See
[`config/config.example.yaml`](config/config.example.yaml) for every option,
and [`docs/configuration.md`](docs/configuration.md) for details on tuning
filtering, scoring, locations, notification tiers, and the dead-source guard.

## Kubernetes

Example manifests for a CronJob, SQLite PVC, ConfigMap and an in-cluster ntfy
server are in [`deploy/`](deploy/). They are plain YAML with no Helm chart or
operator. See [`docs/deployment.md`](docs/deployment.md) for the full walkthrough,
including image pinning, secrets, and the ntfy setup.

## Development

```shell
make test        # go test ./...
make test-race
make vet
make lint
make build
make run         # build and run against config/config.example.yaml
```

## More documentation

- [Configuration](docs/configuration.md)
- [Deployment](docs/deployment.md)
- [Security](docs/security.md)
- [Request etiquette](docs/request-etiquette.md)
- [Changelog](CHANGELOG.md)

## License

[MIT](LICENSE)
