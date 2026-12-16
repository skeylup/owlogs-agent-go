# Changelog

## Unreleased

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

## 0.1.0

- First version of the agent for Laravel Go.
- A negative or oversized `Retry-After` no longer makes the agent send in a loop.
- The dropped-rows notice keeps its count when a send fails with a full buffer, and its columns are cut like any row.
- Fixed a data race when a goroutine of a request logs while the response is being finished.
- A command ending while a send is in flight waits up to a second for the answer before taking the rows over, so they are no longer sent twice.
- An unsigned `user_id` is no longer lost, and large integers keep every digit.
