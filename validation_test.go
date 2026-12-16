package owlogs_test

import (
	"net/url"
	"strings"
	"testing"
)

func assertValidationRow(t *testing.T, row map[string]any) {
	t.Helper()
	context := row["context"].(map[string]any)
	if row["level_name"] != "WARNING" || row["route_name"] != "signup" {
		t.Errorf("row = %v", row)
	}
	fields := context["fields"].([]any)
	if len(fields) != 3 || fields[0] != "email" || context["error_count"] != float64(5) || context["error_bag"] != "default" {
		t.Errorf("context = %v", context)
	}
	errors := context["errors"].(map[string]any)
	if email := errors["email"].([]any); len(email) != 2 {
		t.Errorf("email messages = %v", email)
	}
	if errors["password"] != "********" {
		t.Errorf("the password messages were sent: %v", errors["password"])
	}
	if name := errors["name"].([]any)[0].(string); len([]rune(name)) != 200 {
		t.Errorf("a long message was not cut: %d characters", len([]rune(name)))
	}
}

func TestAJSONValidationFailureIsLoggedWithItsFields(t *testing.T) {
	fake := newFake(t)
	boot(t, fake, nil, nil).PostJSON("/signup", map[string]string{"email": "x"}).AssertStatus(422)

	assertValidationRow(t, fake.wait(t, "validation.failed: POST /signup"))
	for _, row := range fake.received() {
		if strings.HasPrefix(row["message"].(string), "http.response: 422") {
			t.Errorf("the failure was logged twice: %v", row["message"])
		}
	}
}

func TestAFormValidationFailureThatRedirectsBackIsLogged(t *testing.T) {
	fake := newFake(t)
	boot(t, fake, nil, nil).WithoutRedirects().Post("/signup", url.Values{"email": {"x"}}).AssertStatus(302)

	assertValidationRow(t, fake.wait(t, "validation.failed: POST /signup"))
}

func TestEachValidationFailureIsKeptApart(t *testing.T) {
	fake := newFake(t)
	app := boot(t, fake, map[string]string{"OWLOGS_FLUSH_INTERVAL_MS": "300"}, nil)
	for range 3 {
		app.PostJSON("/signup", map[string]string{})
	}

	waitFor(t, "three validation rows", func() bool { return len(withPrefix(fake, "validation.failed:")) == 3 })
}

func TestValidationMessagesCanBeLeftOut(t *testing.T) {
	fake := newFake(t)
	boot(t, fake, map[string]string{"OWLOGS_AUTO_VALIDATION_MESSAGES": "false"}, nil).PostJSON("/signup", nil)

	context := fake.wait(t, "validation.failed: POST /signup")["context"].(map[string]any)
	if _, ok := context["errors"]; ok || len(context["fields"].([]any)) != 3 {
		t.Errorf("context = %v", context)
	}
}

func TestValidationFailuresFallBackToTheResponseLine(t *testing.T) {
	fake := newFake(t)
	boot(t, fake, map[string]string{"OWLOGS_AUTO_VALIDATION_FAILED": "false"}, nil).PostJSON("/signup", nil)

	fake.wait(t, "http.response: 422 POST /signup")
	if rows := withPrefix(fake, "validation.failed:"); len(rows) != 0 {
		t.Errorf("rows = %v", rows)
	}
}

func withPrefix(fake *fakeOwlogs, prefix string) []map[string]any {
	var rows []map[string]any
	for _, row := range fake.received() {
		if strings.HasPrefix(row["message"].(string), prefix) {
			rows = append(rows, row)
		}
	}

	return rows
}
