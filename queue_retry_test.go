package owlogs_test

import (
	"context"
	"strings"
	"testing"

	owlogs "github.com/skeylup/owlogs-agent-go"
	"go.laravel.com/console"
	"go.laravel.com/queue"
	"go.opentelemetry.io/otel/trace"
)

// failStock puts a job that always fails on the queue.
type failStock struct{}

func (failStock) Name() string        { return "stock:fail" }
func (failStock) Description() string { return "Queues a failing job" }

func (failStock) Run(ctx context.Context, _ *console.Console) error {
	_, err := queue.Dispatch(ctx, failingStep{})

	return err
}

// The PHP agent 1.0.24 broke queue:retry: its listener of the retry event read
// the failed-job row as a job and threw. queue:retry must still put the job
// back on its queue with the agent installed, for every tracing setup.
func TestQueueRetryStillWorksWithTheAgent(t *testing.T) {
	for name, tracing := range map[string]func() trace.TracerProvider{
		"without provider": func() trace.TracerProvider { return nil },
		"with provider":    func() trace.TracerProvider { return owlogs.TracerProvider(nil) },
	} {
		t.Run(name, func(t *testing.T) {
			fake := newFake(t)
			app := bootWorkflow(t, fake, tracing())
			failed := "job.failed: " + pkgPath + "failingStep"

			app.Command("stock:fail").AssertSuccessful()
			app.Command("queue:work --stop-when-empty --sleep=0").AssertSuccessful()
			fake.wait(t, failed)

			app.Command("queue:retry all").AssertSuccessful()
			app.Command("queue:work --stop-when-empty --sleep=0").AssertSuccessful()
			waitFor(t, "the retried job to fail again", func() bool { return countRows(fake, failed) == 2 })
		})
	}
}

func countRows(fake *fakeOwlogs, prefix string) int {
	n := 0
	for _, row := range fake.received() {
		if message, _ := row["message"].(string); strings.HasPrefix(message, prefix) {
			n++
		}
	}

	return n
}
