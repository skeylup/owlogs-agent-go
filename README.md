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

laravel.Run(laravel.Options{
	Packages:       []laravel.Package{owlogs.New()},
	TracerProvider: owlogs.TracerProvider(nil), // read "One workflow" before leaving it out
})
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
- in a job: its class, attempt, queue and connection, linked to what dispatched it (see *One workflow*);
- `APP_NAME`, `APP_ENV`, `APP_URL` and the commit of the build;
- the measures of the request, command, task or job, and its duration (see *Measures*).

Logged by the package itself: failed responses (status 400 and above), finished and failed queued jobs, slow queries, failed outgoing requests of the HTTP client, and:

- `validation.failed: <METHOD> <path>` (WARNING) for a request refused by validation, whether it answers 422 JSON or redirects back: the failing field names, up to 2 messages per field (200 characters, those of sensitive fields masked) and counters, never the submitted values. Each submit is its own row, so Owlogs can spot rage submits.
- `job.released_after_exception: <job>` (WARNING) when an attempt fails and the job goes back to the queue, and `job.timed_out: <job>` (ERROR) when a job fails for good on its timeout.
- With `OWLOGS_MEMORY_TRACKING=true`, `[octane.req.leak_signal]` (WARNING, `delta_mb`) when the heap grew by more than `OWLOGS_LEAK_THRESHOLD_MB` during a request, for Owlogs' memory tool. Off by default: the heap is the process's, so requests served at the same time add up.

## One workflow

Owlogs does not only list log lines: it groups everything one request, command or scheduled task causes (events, sync and queued jobs, the jobs those dispatch) into one workflow. The rows share a `trace_id`; each execution has its own `span_id` and names its dispatcher in `parent_span_id`.

**Add `TracerProvider` to `laravel.Options`.** Laravel Go gives packages no hook when a command, a task or a job starts; it only opens a span for each. `owlogs.TracerProvider` uses those spans, so nothing else has to change in your code. It exports nothing.

```go
TracerProvider: owlogs.TracerProvider(nil),
```

| | With `TracerProvider` | Without |
|---|---|---|
| Request and its jobs | automatic | automatic |
| Command or scheduled task and its jobs (each task of `schedule:run` is a workflow) | automatic | `ctx = owlogs.Trace(ctx)` before dispatching, **else the jobs are separate workflows** |
| Job dispatched by a job | automatic | `ctx = owlogs.Trace(ctx)` in the job, else the second one hangs one level too high |
| `job.started` | every attempt | none |
| `job.completed` / `job.failed` of a sync job | yes | none |

A long-running command (`LongRunning()`, such as a daemon) is not one workflow, and Laravel Go opens no span for it: call `owlogs.Trace` on each unit of work before dispatching from it, `TracerProvider` or not.

Without it:

```go
func (ImportStock) Run(ctx context.Context, _ *console.Console) error {
	ctx = owlogs.Trace(ctx) // the command, and the jobs it dispatches, are one workflow
	_, err := queue.Dispatch(ctx, UpdatePrices{})
	return err
}

func (UpdatePrices) Handle(ctx context.Context) error {
	ctx = owlogs.Trace(ctx) // the next job hangs under this one, not under the command
	_, err := queue.Dispatch(ctx, NotifyShop{})
	return err
}
```

**If your application already exports OpenTelemetry traces**, `TracerProvider(nil)` would replace the exporter Laravel builds from the `OTEL_*` variables. Pass your own provider instead, which keeps receiving every span: `owlogs.TracerProvider(yourProvider)`. If you rely on the `OTEL_*` variables, leave `TracerProvider` out: a command and its jobs still share their `trace_id`, without the parent links.

Turning tracing on has effects of its own: Laravel Go creates a span for each database, cache and Redis call, adds `trace_id` and `span_id` to the application's log lines, and sends `traceparent` and `tracestate` (which holds Owlogs' two identifiers) on the outgoing requests of its HTTP client.

**Not available in Laravel Go:** a `job.dispatched` line. The framework tells packages nothing when a job is dispatched. The job shows in the workflow when it starts (`job.started`), under whoever dispatched it.

### Events

Name the events to see in their workflow, as `event.dispatched: <Type>` rows with their exported fields (sensitive keys masked, fields left out above 4 KB):

```go
laravel.Options{
	Listeners: []laravel.Listener{owlogs.LogEvent[events.OrderPlaced]()},
}
```

`OWLOGS_AUTO_EVENT_DISPATCH=true` logs every event of the application without naming them, as the PHP agent does. **It is off by default because it has a cost:** with a listener for every event, Laravel Go's `model.Save` runs each update in a transaction that first reads and locks the row, for every model.

## Measures

Time the parts of a request, a command, a scheduled task or a job, as `Measure` does in the PHP agent:

```go
owlogs.Start(ctx, "generate_pdf", "pages", 3)
// ...
owlogs.Stop(ctx, "generate_pdf") // (duration, true)

err := owlogs.Track(ctx, "call_api", func() error { return client.Sync(ctx) })

owlogs.Checkpoint(ctx, "cache_hit", "key", "user:42") // an instant, no duration
```

The extra arguments are pairs or `slog.Attr`, as in `slog.Info`; they become the measure's `meta`, secrets masked. `Track` records the measure even when the function fails or panics. To measure the same thing from several goroutines at once, use `Track`: `Start` and `Stop` are matched by label.

A row carries, in `measures`, what was recorded before it (`{label, duration_ms, meta}`), as long as that list stays under 4 KB of JSON; past that, rows logged meanwhile carry none. When the unit of work ends, the last row of its workflow still buffered gets the full list, with the unit's own measure (`request`, `command`, `scheduled_task` or `job`), and its duration if that row has none. No row is added, unless you measured something and no row of the unit can still be completed (all sent): one `owlogs.measures` row (INFO) then carries them.

A sync job or a command called by another unit is measured in that unit, and adds its own `job` or `command` entry to it. Without `TracerProvider`, a sync job adds no `job` entry and a `command` entry has no name.

A unit keeps 500 measures and 30 000 bytes of JSON at most (the server drops a larger list whole): measures past either limit are left out, the unit's own always stays.

Once the unit of work has ended, nothing is recorded: work that goes on after the response (a goroutine of the request, say) measures nothing.

A batch that failed to be sent stays in memory. If the server surely did not store it (429, 503, a refused plan, no connection), its rows are completed like any buffered row; after a timeout or another server error they are left as sent, and an `owlogs.measures` row carries your measures.

| Where `Start`, `Track` and `Checkpoint` record | With `TracerProvider` | Without |
|---|---|---|
| Request, and the sync jobs it runs | yes | yes |
| Queued job | yes | yes |
| Command, scheduled task | yes | **no** |
| Sync job run by a command or a task | in that unit | **no** |
| Sync job run by a queued job | in that job | **no** |

Elsewhere (a long-running command, a context that does not come from the unit of work) they do nothing, and `Track` still runs its function.

Differences with the PHP agent: measures travel with the context you pass, not with the process; database queries are not recorded as measures; a row already sent is never completed, so with a small `OWLOGS_BATCH_SIZE` or a long unit of work, look for the full list on the `owlogs.measures` row; that row follows `OWLOGS_LEVEL` and `OWLOGS_SAMPLE_INFO` like any other.

Redaction runs before a row leaves the application, on the context, attributes, request input, job properties, measures and query strings. A key is split into lowercase segments (on every character that is not a letter or a digit, and on camelCase: `cardNumber` is `card`, `number`), then matched against built-in lists shared by every Owlogs agent:

- **Secrets**: `password`, `passphrase`, `secret`, `token`, `key`, `authorization`, `cookie`, `credential`, `signature`, `csrf`, `jwt`, `bearer`, `dsn`, `session_id`, `connection_string`...
- **Payment and Stripe**: `card`, `card_number`, `credit_card`, `cvc`, `cvv`, `last4`, `exp_month`, `exp_year`, `pm_type`, `stripe_id`, `payment_method`, `billing_details`, `customer_email`, `receipt_email`...
- **One-time codes and 2FA**: `otp`, `totp`, `mfa`, `2fa`, `pin`, `two_factor`, `recovery_codes`, `backup_codes`, `verification_code`, `security_code`...
- **Bank**: `iban`, `bic`, `swift`, `rib`, `account_number`, `routing_number`, `sort_code`, `bank_account`...
- **Identity**: `ssn`, `nir`, `nif`, `nino`, `passport`, `tax_id`, `national_id`, `id_card`, `id_number`, `social_security`...

Long patterns match the key with its separators removed (`credit_card` matches `creditCardNumber`); short ones match whole segments only (`pin` hides `user_pin` but never `shipping`). The whole value of a matching key is replaced by `********`, nested objects included. In every other string, card numbers (13 to 19 digits, Luhn-valid), IBANs and JWTs are replaced by `********` too. **Messages, errors and SQL are sent as written** (only the values of attributes are scanned).

`OWLOGS_REDACT_KEYS` adds your own patterns to the built-in lists (matched like the long patterns above). `OWLOGS_REDACT_BUILTIN=false` turns the built-in lists off, and `OWLOGS_REDACT_VALUES=false` the card, IBAN and JWT detectors.

## Interception rules

Your Owlogs workspace can define rules that drop, mask or partly keep a value before it is stored: a JSON path in the context or the measures (`user.email`, `*.token`, `**.password`, `emails.*`), a query parameter of the URL, the IP, the user ID or the user agent. The agent fetches them (`GET` on the ingest URL with `/ingest` replaced by `/rules`, with your key in `X-Api-Key`) and applies them to each row right before it is encoded and sent, **so the value never leaves your server**. `drop` removes the value, `mask` replaces it with `********`, `partial` keeps the domain of an email (`***@example.com`), the network of an IP (`203.0.113.0`) or the first and last two characters of any other text (`Ad***ce`; a short text or a number is hidden whole). Keys are compared without case, and a rule on a key hides everything under it.

The rules never get in the way of your application:

- they are fetched in a goroutine of the agent, with a 2 second timeout, once when the first row is logged and then every 10 minutes (`ETag` and `If-None-Match`: an unchanged list costs a `304`); log calls and flushes never wait for them, and the compiled rules are swapped atomically, so rows are read without a lock;
- anything that goes wrong (a 5xx, a timeout, a body that is not the list of rules) keeps the last good rules in place and logging as it was. A `401`, `403`, `404` or `410` is asked again in an hour, any other failure after a minute, doubling up to ten;
- a rule the agent cannot read is skipped. `hash` rules are left to the server: the agent never holds the key, so the value goes out as logged and the server hashes it when it stores the row;
- the first send in the background waits for the first answer about the rules (twice the timeout at most); a command that ends before the answer arrives sends its last rows without waiting, and the server applies the same rules again when it stores them.

`OWLOGS_RULES=false` turns the rules off (no request is made). `OWLOGS_RULES_URL` sets where they are fetched; by default it is `OWLOGS_INGEST_URL` with its trailing `/ingest` replaced by `/rules`, and an ingest URL that does not end with `/ingest` has no rules URL (so no request) until you set one.

## Settings

| Variable | Default | Role |
|---|---|---|
| `OWLOGS_ENABLED` | `true` | Turns the package off |
| `OWLOGS_INGEST_URL` | Owlogs | Ingest endpoint |
| `OWLOGS_RULES` | `true` | `false` turns the interception rules off: no request for them, rows go out as logged |
| `OWLOGS_RULES_URL` | the ingest URL with `/ingest` replaced by `/rules` | Where the interception rules are fetched |
| `OWLOGS_LEVEL` | `info` | Lowest level sent |
| `OWLOGS_REDACT_KEYS` | | Extra key patterns, comma-separated, added to the built-in lists |
| `OWLOGS_REDACT_BUILTIN` | `true` | `false` turns the built-in key lists off (only `OWLOGS_REDACT_KEYS` is hidden) |
| `OWLOGS_REDACT_VALUES` | `true` | `false` turns off the card number, IBAN and JWT detectors |
| `OWLOGS_IGNORED_PATHS` | | Paths whose failed responses are not logged, such as `broadcasting/*` |
| `OWLOGS_HTTP_RESPONSE_MIN_STATUS` | `400` | First status logged |
| `OWLOGS_SLOW_QUERY_MS` | `500` | Slow query threshold, `0` to turn off |
| `OWLOGS_AUTO_ROUTE_MATCHED` | `true` | One `route.matched` line per request, which puts it in its workflow |
| `OWLOGS_AUTO_JOBS` | `true` | Started, finished and failed jobs |
| `OWLOGS_AUTO_EVENT_DISPATCH` | `false` | `event.dispatched` for every event of the application (read *Events* first) |
| `OWLOGS_IGNORED_EVENTS` | | Events left out, such as `events.Heartbeat*` |
| `OWLOGS_AUTO_HTTP_CLIENT` | `true` | Failed outgoing requests |
| `OWLOGS_AUTO_VALIDATION_FAILED` | `true` | `validation.failed` rows; `false` keeps the plain `http.response` line |
| `OWLOGS_AUTO_VALIDATION_MESSAGES` | `true` | Messages in `validation.failed`; `false` sends the field names only |
| `OWLOGS_AUTO_JOB_RELEASED_AFTER_EXCEPTION` | `true` | Attempts that failed and will be retried |
| `OWLOGS_AUTO_JOB_TIMED_OUT` | `true` | Jobs that failed on their timeout |
| `OWLOGS_MEMORY_TRACKING` | `false` | Leak signals per request |
| `OWLOGS_LEAK_THRESHOLD_MB` | `5` | Heap growth that makes a leak signal |
| `OWLOGS_SAMPLE_<LEVEL>` | `1` | Share of the rows of a level that is kept, `0` to `1` |
| `OWLOGS_BATCH_SIZE` | `50` | Rows that trigger a send |
| `OWLOGS_FLUSH_INTERVAL_MS` | `2000` | Longest wait before a send |
| `OWLOGS_BUFFER_MAX_ROWS` | `5000` | Rows kept while the server is unreachable |
| `OWLOGS_TIMEOUT` | `10` | Seconds per request |
| `OWLOGS_GIT_SHA` | from the build | Commit shown on rows |

To see slow queries, failed outgoing requests and the end of commands, the package reads debug records whatever `LOG_LEVEL` is; the application writes only what its own level allows. With OpenTelemetry tracing on, Laravel Go also records those debug lines as span events.

## Delivery

Rows are buffered in memory and sent in the background, never during the request. Each batch carries an `X-Owlogs-Batch-Id`; a batch sent again (a timeout, a 5xx, a command taking over a send in flight) keeps its id, so the server stores it once. A batch refused as too large (413) is sent again in halves, down to one row; `Retry-After` (seconds or a date) sets the pause after a 429 or a 5xx; rows the server sets aside in an accepted batch are reported on stderr. They are sent when a command ends, `serve` and `queue:work` included. A process that crashes or is killed loses what it had not sent yet.

## Development

```sh
go test ./...
```

On macOS, add `-ldflags=-linkmode=external` if a test binary fails with `missing LC_UUID`.

## Contributing

This repository is a published copy, rewritten at each release: pull requests are not merged here. Please open an issue instead.

## License

MIT
