package owlogs_test

import (
	"log/slog"
	"net/http"
	"strings"
	"testing"
	"time"
)

// The ingest URL ends with /ingest, as the real one does: the rules are asked
// where the server keeps them.
func withRules(fake *fakeOwlogs, env map[string]string) map[string]string {
	vars := map[string]string{"OWLOGS_INGEST_URL": fake.URL + "/api/owlogs/ingest"}
	for name, value := range env {
		vars[name] = value
	}

	return vars
}

const workspaceRules = `{"rules":[
	{"target":"context","path":"order","action":"mask"},
	{"target":"json","path":"**.brand","action":"drop"},
	{"target":"context","path":"payload.name","action":"partial"},
	{"target":"context","path":"tenant","action":"hash"},
	{"target":"uri","path":"email","action":"drop"},
	{"target":"ip","path":null,"action":"partial"},
	{"target":"nowhere","path":"x","action":"mask"}
]}`

func TestTheRulesOfTheWorkspaceAreAppliedBeforeTheRowsLeave(t *testing.T) {
	fake := newFake(t)
	fake.serveRulesWith(reply(200, workspaceRules, "ETag", `"v1"`))
	app := boot(t, fake, withRules(fake, nil), nil)

	app.Get("/orders/42?page=2&email=ada%40example.com").AssertOK()

	row := fake.wait(t, "showing the order")
	context := row["context"].(map[string]any)
	invoice := context["invoice"].(map[string]any)
	payload := context["payload"].(map[string]any)
	if context["order"] != "********" || payload["Name"] != "********" || payload["Password"] != "********" {
		t.Errorf("context = %v", context)
	}
	if _, kept := invoice["brand"]; kept || invoice["cvc_secret"] != "********" {
		t.Errorf("invoice = %v", invoice)
	}
	// The server hashes: the agent never holds the key.
	if context["tenant"] != "acme" {
		t.Errorf("tenant = %v", context["tenant"])
	}
	if row["uri"] != "GET /orders/42?page=2" {
		t.Errorf("uri = %v", row["uri"])
	}
	if ip, _ := row["ip"].(string); !strings.HasSuffix(ip, ".0") && !strings.HasSuffix(ip, "::") {
		t.Errorf("ip = %v", row["ip"])
	}
	asked := fake.rulesRequests()
	if len(asked) == 0 || asked[0].path != "/api/owlogs/rules" || asked[0].header.Get("X-Api-Key") != "test-key" ||
		!strings.HasPrefix(asked[0].header.Get("User-Agent"), "owlogs-agent-go/") || asked[0].header.Get("If-None-Match") != "" {
		t.Errorf("the rules were asked as %+v", asked)
	}
}

func TestRowsAreSentAsLoggedWhenTheRulesAreOff(t *testing.T) {
	fake := newFake(t)
	fake.serveRulesWith(reply(200, workspaceRules))
	app := boot(t, fake, withRules(fake, map[string]string{"OWLOGS_RULES": "false"}), nil)

	app.Get("/orders/42?page=2&email=ada%40example.com").AssertOK()

	row := fake.wait(t, "showing the order")
	if context := row["context"].(map[string]any); context["order"] != float64(42) || row["uri"] != "GET /orders/42?page=2&email=ada%40example.com" {
		t.Errorf("row = %v", row)
	}
	if asked := fake.rulesRequests(); len(asked) != 0 {
		t.Errorf("the rules were asked %d times", len(asked))
	}
}

// An ingest URL that does not end with /ingest has no rules next to it.
func TestWithoutAnIngestURLOfTheServerThereAreNoRules(t *testing.T) {
	fake := newFake(t)
	fake.serveRulesWith(reply(200, workspaceRules))
	app := boot(t, fake, nil, nil)

	app.Get("/orders/42").AssertOK()

	if row := fake.wait(t, "showing the order"); row["context"].(map[string]any)["order"] != float64(42) {
		t.Errorf("row = %v", row)
	}
	if asked := fake.rulesRequests(); len(asked) != 0 {
		t.Errorf("the rules were asked %d times", len(asked))
	}
}

func TestTheRulesCanBeAskedElsewhere(t *testing.T) {
	fake, rules := newFake(t), newFake(t)
	rules.serveRulesWith(reply(200, workspaceRules))
	app := boot(t, fake, withRules(fake, map[string]string{"OWLOGS_RULES_URL": rules.URL + "/elsewhere/rules"}), nil)

	app.Get("/orders/42").AssertOK()

	row := fake.wait(t, "showing the order")
	if row["context"].(map[string]any)["order"] != "********" {
		t.Errorf("row = %v", row)
	}
	if asked := rules.rulesRequests(); len(asked) == 0 || asked[0].path != "/elsewhere/rules" {
		t.Errorf("asked %+v", asked)
	}
	if asked := fake.rulesRequests(); len(asked) != 0 {
		t.Errorf("the derived URL was asked too: %+v", asked)
	}
}

// Whatever the rules server does, the logs go out as they were logged.
func TestARulesServerThatFailsLeavesLoggingAlone(t *testing.T) {
	for name, answer := range map[string]http.HandlerFunc{
		"unauthorized": reply(401, `{"error":"unauthorized"}`),
		"missing":      reply(404, ""),
		"gone":         reply(410, ""),
		"broken":       reply(500, "<html>oops</html>"),
		"invalid":      reply(200, `{"rules":`),
		"unexpected":   reply(200, `{"workspace":"acme"}`),
		"redirect":     reply(302, "", "Location", "http://127.0.0.1:1/rules"),
	} {
		t.Run(name, func(t *testing.T) {
			fake := newFake(t)
			fake.serveRulesWith(answer)
			app := boot(t, fake, withRules(fake, nil), nil)

			app.Get("/orders/42?email=ada%40example.com").AssertOK()

			row := fake.wait(t, "showing the order")
			if row["context"].(map[string]any)["order"] != float64(42) || row["uri"] != "GET /orders/42?email=ada%40example.com" {
				t.Errorf("row = %v", row)
			}
			if len(fake.rulesRequests()) == 0 {
				t.Error("the rules were not asked")
			}
		})
	}
}

// A server that never answers costs the application nothing: the log call, the
// command that ends with a send and the rows themselves are as quick as
// without it.
func TestARulesServerThatNeverAnswersDoesNotDelayTheApplication(t *testing.T) {
	fake := newFake(t)
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	fake.serveRulesWith(func(_ http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-release:
		}
	})
	app := boot(t, fake, withRules(fake, map[string]string{"OWLOGS_FLUSH_INTERVAL_MS": never}), &report{})

	started := time.Now()
	slog.InfoContext(app.Context(), "a line before the command")
	app.Command("report:run").AssertSuccessful()

	if took := time.Since(started); took > time.Second {
		t.Errorf("the command and its log lines took %v", took)
	}
	if rows := fake.received(); len(rows) != 3 {
		t.Errorf("rows = %v", messages(rows))
	}
	if len(fake.rulesRequests()) == 0 {
		t.Error("the rules were not asked")
	}
}
