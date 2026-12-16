package owlogs

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"runtime/metrics"

	"go.laravel.com/web"
)

const (
	// heapMetric is the heap held by objects, live or not yet swept. Reading
	// it does not stop the world, unlike runtime.ReadMemStats.
	heapMetric = "/memory/classes/heap/objects:bytes"
	bytesPerMB = 1 << 20
)

// memoryAtStart is the heap before a request, or 0 when tracking is off.
func (a *agent) memoryAtStart() uint64 {
	if !a.settings.memoryTracking {
		return 0
	}

	return heapBytes()
}

// memoryAtEnd logs `[octane.req.leak_signal]` when the heap grew by more than
// OWLOGS_LEAK_THRESHOLD_MB during the request, the line Owlogs' memory tool
// ranks routes by (kind=leaks). The heap is the process's: requests served at
// the same time add up, hence off by default (OWLOGS_MEMORY_TRACKING).
func (a *agent) memoryAtEnd(ctx context.Context, state *requestState, start uint64) {
	if start == 0 {
		return
	}
	end := heapBytes()
	if end <= start {
		return
	}
	deltaMB := int((end - start) / bytesPerMB)
	startMB := int(start / bytesPerMB)
	if deltaMB < a.settings.leakThresholdMB || startMB < a.settings.bootSkipMB {
		return
	}
	r := state.request
	a.event(ctx, slog.LevelWarn, fmt.Sprintf("[octane.req.leak_signal] worker retained %dMB after request", deltaMB), func(out *row) {
		out.Context = map[string]any{
			"delta_mb":   deltaMB,
			"start_mb":   startMB,
			"end_mb":     int(end / bytesPerMB),
			"uri":        a.uriOf(r),
			"method":     r.Method,
			"route_name": state.route.Name,
			"worker_pid": os.Getpid(),
		}
	})
}

func heapBytes() uint64 {
	sample := []metrics.Sample{{Name: heapMetric}}
	metrics.Read(sample)
	if sample[0].Value.Kind() != metrics.KindUint64 {
		return 0
	}

	return sample[0].Value.Uint64()
}

// uriOf is the path of r and its query, secrets hidden.
func (a *agent) uriOf(r *web.Request) string {
	if query := a.redact.query(r.URL.RawQuery); query != "" {
		return r.URL.Path + "?" + query
	}

	return r.URL.Path
}
