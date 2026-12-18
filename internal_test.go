package owlogs

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"strings"
	"testing"
	"time"
)

// These tests reach what the public package cannot provoke.

func quiet() *agent {
	return newAgent(settings{maxRows: 10, batchSize: 100, interval: time.Hour, timeout: time.Second})
}

func TestTheApplicationsHandlerReceivesWhatItsLevelAllows(t *testing.T) {
	var written bytes.Buffer
	next := slog.NewJSONHandler(&written, &slog.HandlerOptions{Level: slog.LevelWarn})
	a := quiet()
	logger := slog.New(&handler{next: next, agent: a}).With("app", "shop").WithGroup("order").With("id", 4)

	logger.Info("unwritten")
	logger.Debug("unwritten debug")
	logger.Warn("written", "total", 12)

	var line map[string]any
	if err := json.Unmarshal(written.Bytes(), &line); err != nil {
		t.Fatalf("%v: %s", err, written.String())
	}
	order := line["order"].(map[string]any)
	if line["msg"] != "written" || line["app"] != "shop" || order["id"] != float64(4) || order["total"] != float64(12) {
		t.Errorf("line = %v", line)
	}
	if len(a.rows) != 2 {
		t.Errorf("the agent holds %d rows", len(a.rows))
	}
}

func TestAPanicOfTheAgentDoesNotReachTheLogCall(t *testing.T) {
	a := quiet()
	a.seen = nil

	slog.New(&handler{next: slog.DiscardHandler, agent: a}).Info("boom")

	// The buffer is not left locked.
	if !a.mu.TryLock() {
		t.Fatal("the buffer is still locked")
	}
	a.mu.Unlock()
}

func TestARowThatCannotBeEncodedDoesNotHoldTheOthersBack(t *testing.T) {
	a := quiet()
	a.push(&row{Message: "broken", Context: map[string]any{"channel": make(chan int)}})
	a.push(&row{Message: "sound"})

	_, body, _ := a.take(false)
	if !strings.Contains(string(body), "sound") || strings.Contains(string(body), "broken") || len(a.rows) != 0 {
		t.Errorf("body = %s, %d rows left", body, len(a.rows))
	}
	a.push(&row{Message: "broken", Context: map[string]any{"channel": make(chan int)}})
	if batch, body, _ := a.take(false); batch != nil || body != nil {
		t.Errorf("body = %s", body)
	}
}

func TestAFlushGivesUpWithItsContext(t *testing.T) {
	a := quiet()
	a.push(&row{Message: "kept"})
	a.sending <- struct{}{}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	a.flush(ctx, true)

	if len(a.rows) != 1 {
		t.Errorf("%d rows left", len(a.rows))
	}
}

// The application's own handler may not survive such a value, so the agent is
// asked alone.
func TestAValueThatHoldsItselfBecomesItsType(t *testing.T) {
	cyclic := map[string]any{}
	cyclic["self"] = cyclic

	if got := plain(cyclic); got != "map[string]interface {}" {
		t.Errorf("plain = %v", got)
	}
}

func TestASecretParameterIsHiddenEvenWhenItsNameCannotBeDecoded(t *testing.T) {
	if got := newRedactor(false, []string{"token"}, false).query("token%zz=abc&page=2"); got != "token%zz=********&page=2" {
		t.Errorf("query = %q", got)
	}
}

// slog.Logger does not pass an empty group on; another caller of a handler may.
func TestAnEmptyGroupNameChangesNothing(t *testing.T) {
	h := &handler{next: slog.DiscardHandler, agent: quiet()}

	if got := h.WithGroup(""); got != slog.Handler(h) {
		t.Errorf("handler = %v", got)
	}
}

func TestPathsOfTheBuildMachineAreShortened(t *testing.T) {
	for file, want := range map[string]string{
		workingDir + "/app/jobs/charge.go":      "app/jobs/charge.go",
		"/home/ada/go/pkg/mod/acme.dev@v1/x.go": "acme.dev@v1/x.go",
		"/home/ada/projects/shop/app/orders.go": "shop/app/orders.go",
		"/orders.go":                            "/orders.go",
		"github.com/acme/shop/app/orders.go":    "github.com/acme/shop/app/orders.go",
	} {
		if got := shorten(file); got != want {
			t.Errorf("shorten(%q) = %q, want %q", file, got, want)
		}
	}
}
