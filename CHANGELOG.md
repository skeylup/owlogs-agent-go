# Changelog

## 0.4.0 - 2026-12-18

- Added: interception rules. The rules of your workspace (drop, mask or partly keep a JSON path of the context or measures, a query parameter of the URL, the IP, the user ID or the user agent) are fetched from the server in the background and applied to every row before it is sent, so the value never leaves your server. They are asked once at the start (2 second timeout) and every 10 minutes (`ETag`), never in the way of a log call or a flush; a server that fails, times out or answers something else keeps the last good rules in place. `OWLOGS_RULES=false` turns them off, `OWLOGS_RULES_URL` changes where they are fetched.
- `hash` rules stay on the server: the agent never holds the key, so it leaves the value as logged for the server to hash.
- `provider.Shutdown` and a second `Register` stop the fetch of the rules of the agent they replace.

## 0.3.0 - 2026-12-17

- Redaction v2, the same lists as the other Owlogs agents: keys are split into segments (`cardNumber` is `card`, `number`) and matched against built-in lists of secrets, payment and Stripe data (`card`, `cvc`, `last4`, `pm_type`, `stripe_id`, `payment_method`, `billing_details`, `receipt_email`...), one-time codes and 2FA (`otp`, `pin`, `mfa`...), bank details (`iban`, `account_number`...) and identity (`ssn`, `passport`, `tax_id`...). Short patterns match whole segments only: `pin` never hides `shipping`.
- Card numbers (Luhn), IBANs and JWTs found in any string value are replaced by `********` (`OWLOGS_REDACT_VALUES=false` turns it off).
- `OWLOGS_REDACT_BUILTIN=false` turns the built-in lists off.
- Behaviour change: `OWLOGS_REDACT_KEYS` no longer replaces the default list, it adds your own patterns to the built-in ones, and is empty by default. A value that used to be listed there still works, it is just redundant now.
- More values are hidden than before (for example any key with the segment `card`, such as a `card` group of attributes): check your dashboards if you relied on them.

## 0.2.0 - 2026-12-16

- Measures: `owlogs.Start`, `owlogs.Stop`, `owlogs.Track` and `owlogs.Checkpoint`, sent in the `measures` of the rows. Commands and scheduled tasks need `owlogs.TracerProvider`.
- Every request, command, scheduled task and queued job gets a measure of its own (`request`, `command`, `scheduled_task`, `job`): the last row of its workflow still buffered carries the full list and the duration. An `owlogs.measures` row is added only for your own measures when no row is left to carry them.
- A sync job or a command called by another unit adds its `job` or `command` entry to that unit's measures.
- Limits: 500 measures and 30 000 bytes per unit; rows logged before the unit ends copy the list only while it is under 4 KB.

## 0.1.0 - 2026-12-16

- `owlogs.TracerProvider` in `laravel.Options`: commands, scheduled tasks and jobs dispatching jobs join their workflow without `owlogs.Trace`; `job.started` for every attempt, `job.completed` and `job.failed` for sync jobs.
- `event.dispatched: <Type>` for the events named with `owlogs.LogEvent[T]()`, or for all of them with `OWLOGS_AUTO_EVENT_DISPATCH=true` (off by default: it makes `model.Save` lock and read the row first); `OWLOGS_IGNORED_EVENTS`.
- A request and its jobs read as one workflow: every job attempt has its own `span_id`, and `owlogs.Trace(ctx)` links the jobs of a command, a task or another job.
- `route.matched: <METHOD> <path>` (INFO) for every request (`OWLOGS_AUTO_ROUTE_MATCHED`).
- The worker's error report of a job is a `queue` row, not a `cli` one.
- Identical rows of two executions are no longer merged.
- `validation.failed: <METHOD> <path>` for requests refused by validation (422 JSON or redirect back), with the failing fields, a few redacted messages and counters (`OWLOGS_AUTO_VALIDATION_FAILED`, `OWLOGS_AUTO_VALIDATION_MESSAGES`). These rows are never merged.
- `job.released_after_exception` and `job.timed_out` (`OWLOGS_AUTO_JOB_RELEASED_AFTER_EXCEPTION`, `OWLOGS_AUTO_JOB_TIMED_OUT`).
- `[octane.req.leak_signal]` per request with `OWLOGS_MEMORY_TRACKING=true` (off by default).
- Every batch carries an `X-Owlogs-Batch-Id`, kept when it is sent again: the server stores it once, which ends the duplicates of a send taken over at the end of a command.
- A batch refused with 413 is sent again in halves instead of being dropped; `Retry-After` may be a date; rows set aside by the server are reported.
- First version of the agent for Laravel Go.
- A negative or oversized `Retry-After` no longer makes the agent send in a loop.
- The dropped-rows notice keeps its count when a send fails with a full buffer, and its columns are cut like any row.
- Fixed a data race when a goroutine of a request logs while the response is being finished.
- A command ending while a send is in flight waits up to a second for the answer before taking the rows over, so they are no longer sent twice.
- An unsigned `user_id` is no longer lost, and large integers keep every digit.
