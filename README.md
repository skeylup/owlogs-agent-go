# owlogs-agent-go

Send the logs of a [Laravel Go](https://laravel.com/go) application to [Owlogs](https://www.owlogs.com).

Requires Go 1.27 and `go.laravel.com` v0.3.0 or later. Laravel Go is in beta: a release before 1.0 may break this package.

## Install

```sh
go get github.com/skeylup/owlogs-agent-go
```

List the package in `bootstrap/app.go`:

```go
import owlogs "github.com/skeylup/owlogs-agent-go"

Packages: []laravel.Package{owlogs.New()},
```

and set your key:

```sh
OWLOGS_API_KEY=your-key
```

Without a key the package does nothing. Log as usual with `slog`, passing the context (`slog.InfoContext`) so that each row knows its request or job.

## What is sent

Rows are posted as gzipped JSON to `OWLOGS_INGEST_URL` (default `https://www.owlogs.com/api/owlogs/ingest`), with your key in the `X-Api-Key` header. A row holds:

- the message, level and time, and the attributes of the record and of `log.With`;
- the file, line and function that logged, and for errors a stack trace;
- during a request: method, path, query, route, client IP, user agent and signed-in user ID;
- in a job: its class, attempt, queue and connection, linked to the request that dispatched it;
- `APP_NAME`, `APP_ENV`, `APP_URL` and the commit of the build.

Logged by the package itself: failed responses (status 400 and above), finished and failed queued jobs, slow queries, failed outgoing requests of the HTTP client.

Values whose key contains `password`, `secret`, `token`, `key`, `authorization`, `cookie`, `credit_card` or `two_factor` are replaced by `********`, in attributes and in query strings. **Messages, errors and SQL are sent as written.**

## Settings

| Variable | Default | Role |
|---|---|---|
| `OWLOGS_ENABLED` | `true` | Turns the package off |
| `OWLOGS_INGEST_URL` | Owlogs | Ingest endpoint |
| `OWLOGS_LEVEL` | `info` | Lowest level sent |
| `OWLOGS_REDACT_KEYS` | see above | Comma-separated key patterns |
| `OWLOGS_IGNORED_PATHS` | | Paths whose failed responses are not logged, such as `broadcasting/*` |
| `OWLOGS_HTTP_RESPONSE_MIN_STATUS` | `400` | First status logged |
| `OWLOGS_SLOW_QUERY_MS` | `500` | Slow query threshold, `0` to turn off |
| `OWLOGS_AUTO_JOBS` | `true` | Finished and failed jobs |
| `OWLOGS_AUTO_HTTP_CLIENT` | `true` | Failed outgoing requests |
| `OWLOGS_SAMPLE_<LEVEL>` | `1` | Share of the rows of a level that is kept, `0` to `1` |
| `OWLOGS_BATCH_SIZE` | `50` | Rows that trigger a send |
| `OWLOGS_FLUSH_INTERVAL_MS` | `2000` | Longest wait before a send |
| `OWLOGS_BUFFER_MAX_ROWS` | `5000` | Rows kept while the server is unreachable |
| `OWLOGS_TIMEOUT` | `10` | Seconds per request |
| `OWLOGS_GIT_SHA` | from the build | Commit shown on rows |

To see slow queries, failed outgoing requests and the end of commands, the package reads debug records whatever `LOG_LEVEL` is; the application writes only what its own level allows. With OpenTelemetry tracing on, Laravel Go also records those debug lines as span events.

## Delivery

Rows are buffered in memory and sent in the background, never during the request. They are sent when a command ends, `serve` and `queue:work` included. A process that crashes or is killed loses what it had not sent yet.

## Development

```sh
go test ./...
```

On macOS, add `-ldflags=-linkmode=external` if a test binary fails with `missing LC_UUID`.

## License

MIT
