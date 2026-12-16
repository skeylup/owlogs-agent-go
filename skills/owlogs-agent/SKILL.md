---
name: owlogs-agent
description: Use when adding, reviewing or debugging logging in a Laravel Go application that uses github.com/skeylup/owlogs-agent-go (Owlogs), or when its logs do not show as one workflow.
---

# Owlogs in a Laravel Go application

Owlogs groups everything one request, command or scheduled task causes (events, sync and queued jobs, the jobs those dispatch) into one workflow, to debug it from start to end. Keep that workflow whole.

## Setup

```go
laravel.Run(laravel.Options{
	Packages:       []laravel.Package{owlogs.New()},
	TracerProvider: owlogs.TracerProvider(nil),
})
```

`TracerProvider` matters: without it, the jobs of a command or a scheduled task are separate workflows, a job dispatched by a job hangs one level too high, and there is no `job.started`.

- The application already passes a `TracerProvider`: wrap it, `owlogs.TracerProvider(theirs)`.
- The application exports traces through `OTEL_*` variables only: do not add it (it would replace that exporter). Then call `ctx = owlogs.Trace(ctx)` at the start of every command, scheduled task and job that dispatches jobs.

## Events

Every new event worth following gets a listener in `laravel.Options.Listeners`: `owlogs.LogEvent[events.OrderPlaced]()`. Do not turn on `OWLOGS_AUTO_EVENT_DISPATCH` without saying what it costs: every `model.Save` then reads and locks the row in a transaction.

## Writing code

- Always log with the context: `slog.InfoContext(ctx, …)`. A row logged without it belongs to no workflow.
- Dispatch with the context at hand (`queue.Dispatch(ctx, …)`), never `context.Background()`: that cuts the workflow.
- Laravel Go cannot tell packages that a job was dispatched. Where the moment matters, log it: `slog.InfoContext(ctx, "job.dispatched: UpdatePrices")`.
- Do not log what the package already logs: requests, `route.matched`, events named with `LogEvent` (`event.dispatched`), job start and end, failed responses, slow queries, failed outgoing requests, validation failures.
- Log actions and decisions (state changes, external calls, branches, failures), not reads. Never log passwords, tokens or card data: messages and errors are sent as written.
