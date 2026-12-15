package owlogs_test

import (
	"encoding/json"
	"log/slog"
	"os"
	"reflect"
	"strings"
	"testing"
)

// The ingest contract shared with the server and the other agents lives in the
// Owlogs monorepo; these tests skip in the published copy of this package.
// OWLOGS_CONTRACT_WRITE=1 rewrites the batch recorded there.
const contractDir = "../../crates/owlogs-protocol/contract"

func contract(t *testing.T, name string, into any) {
	t.Helper()
	data, err := os.ReadFile(contractDir + "/" + name)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, into); err != nil {
		t.Fatal(err)
	}
}

func shape(rows []map[string]any) []map[string]string {
	shapes := make([]map[string]string, len(rows))
	for i, row := range rows {
		shapes[i] = map[string]string{}
		for key, value := range row {
			shapes[i][key] = reflect.TypeOf(value).String()
		}
	}

	return shapes
}

func TestTheShippedBatchFollowsTheContract(t *testing.T) {
	if _, err := os.Stat(contractDir); err != nil {
		t.Skip("the contract lives in the owlogs-rust monorepo")
	}
	fake := newFake(t)
	app := boot(t, fake, map[string]string{"OWLOGS_GIT_SHA": "abc1234"}, nil)
	app.Get("/orders/42?page=2").AssertOK()
	fake.wait(t, "showing the order")
	app.Get("/boom").AssertStatus(500)
	fake.wait(t, "http.response: 500")
	slog.Warn("Café résumé 日本語", "long", strings.Repeat("é", 100))
	fake.wait(t, "Café")
	rows := fake.received()

	var limits struct {
		MaxLogs  int            `json:"max_logs_per_request"`
		Columns  map[string]int `json:"text_columns"`
		Required []string       `json:"required_fields"`
	}
	contract(t, "limits.json", &limits)
	for i, row := range rows {
		for _, field := range limits.Required {
			if value, _ := row[field].(string); value == "" {
				t.Errorf("row %d lacks %s", i, field)
			}
		}
		for column, limit := range limits.Columns {
			if value, ok := row[column].(string); ok && len(value) > limit {
				t.Errorf("row %d: %s is longer than %d", i, column, limit)
			}
		}
	}
	encoded, err := json.MarshalIndent(map[string]any{"logs": rows}, "", "    ")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(encoded), "/Users/") || strings.Contains(string(encoded), "/home/") {
		t.Error("the batch shows a path of the machine")
	}

	if os.Getenv("OWLOGS_CONTRACT_WRITE") == "1" {
		if err := os.WriteFile(contractDir+"/generated/go-agent.json", append(encoded, '\n'), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	var recorded struct {
		Logs []map[string]any `json:"logs"`
	}
	contract(t, "generated/go-agent.json", &recorded)
	if got, want := shape(rows), shape(recorded.Logs); !reflect.DeepEqual(got, want) {
		t.Errorf("the shape of the batch changed:\n got %v\nwant %v", got, want)
	}
}
