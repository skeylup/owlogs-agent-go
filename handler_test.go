package owlogs_test

import (
	"context"
	"log/slog"
	"reflect"
	"sync"
	"testing"

	owlogs "github.com/skeylup/owlogs-agent-go"

	"go.laravel.com"
	"go.laravel.com/config"
	"go.laravel.com/laraveltest"
	"go.laravel.com/routing"
	"go.laravel.com/web"
)

func TestTheAttributesAndGroupsOfALoggerAreSent(t *testing.T) {
	rows := send(t, nil, func(ctx context.Context) {
		base := slog.Default().With("service", "billing", "api_key", "sk_live")
		grouped := base.WithGroup("payment").With("provider", "stripe", "secret", "whsec")
		grouped.WithGroup("invoice").InfoContext(ctx, "nested", "brand", "visa", "token", "tok")
		base.InfoContext(ctx, "base")
		base.WithGroup("").WithGroup("unused").InfoContext(ctx, "empty group")
		slog.Default().WithGroup("password").InfoContext(ctx, "secret group", "value", "hunter2")
	})

	top := map[string]any{"service": "billing", "api_key": "********"}
	for i, want := range []map[string]any{
		{"service": "billing", "api_key": "********", "payment": map[string]any{
			"provider": "stripe", "secret": "********",
			"invoice": map[string]any{"brand": "visa", "token": "********"},
		}},
		// The derived loggers did not change their parent.
		top,
		top,
		{"password": "********"},
	} {
		if !reflect.DeepEqual(rows[i]["context"], want) {
			t.Errorf("%s: context = %v, want %v", rows[i]["message"], rows[i]["context"], want)
		}
	}
}

type member struct{ id string }

func (m member) AuthIdentifier() string {
	if m.id == "" {
		panic("no identifier")
	}

	return m.id
}
func (member) AuthPassword() string      { return "" }
func (member) AuthRememberToken() string { return "" }

// serve boots an application with its own routes.
func serve(t *testing.T, fake *fakeOwlogs, env map[string]string, routes func(*routing.Router, *config.Config)) *laraveltest.Client {
	t.Helper()
	vars := map[string]string{"OWLOGS_API_KEY": "test-key", "OWLOGS_INGEST_URL": fake.URL, "OWLOGS_FLUSH_INTERVAL_MS": "20"}
	for name, value := range env {
		vars[name] = value
	}
	previous := slog.Default()
	t.Cleanup(func() { slog.SetDefault(previous) })

	return laraveltest.New(t, laravel.Options{
		Packages: []laravel.Package{owlogs.New()},
		Routes:   laravel.Routes{Web: routes},
		LogHandler: func(next slog.Handler, _ *config.Env) (slog.Handler, error) {
			slog.SetDefault(slog.New(next))

			return next, nil
		},
	}, laraveltest.Env(vars))
}

func TestARequestCarriesTheSignedInUser(t *testing.T) {
	fake := newFake(t)
	client := boot(t, fake, nil, nil)

	client.ActingAs(&member{id: "u-77"}).Get("/orders/1").AssertOK()
	if row := fake.wait(t, "showing the order"); row["user_id"] != "u-77" {
		t.Errorf("user_id = %v", row["user_id"])
	}
}

func TestAUserWhoseIdentifierPanicsDoesNotBreakTheRequest(t *testing.T) {
	fake := newFake(t)

	boot(t, fake, nil, nil).ActingAs(&member{}).Get("/orders/1").AssertOK()
	if row := fake.wait(t, "showing the order"); row["user_id"] != nil {
		t.Errorf("user_id = %v", row["user_id"])
	}
}

// Meant for -race: a goroutine of the request logs while the response is
// being finished.
func TestAGoroutineOfARequestMayLogWhileItEnds(t *testing.T) {
	fake := newFake(t)
	var group sync.WaitGroup
	client := serve(t, fake, nil, func(route *routing.Router, _ *config.Config) {
		route.Get("/spawn", func(r *web.Request) *web.Response {
			ctx := context.WithoutCancel(r.Context())
			started := make(chan struct{})
			group.Add(1)
			go func() {
				defer group.Done()
				for i := range 200 {
					slog.InfoContext(ctx, "from the goroutine", "i", i)
					if i == 0 {
						close(started)
					}
				}
			}()
			<-started

			return web.Text("ok")
		})
	})

	client.ActingAs(&member{id: "u-5"}).Get("/spawn").AssertOK()
	group.Wait()
	if row := fake.wait(t, "from the goroutine"); row["user_id"] != "u-5" || row["uri"] != "GET /spawn" {
		t.Errorf("row = %v", row)
	}
}

// Locally the framework logs each request itself, outside every middleware.
func TestALineOfTheFrameworkAfterTheRequestIsAttachedToIt(t *testing.T) {
	fake := newFake(t)
	client := serve(t, fake, map[string]string{"APP_ENV": "local"}, func(route *routing.Router, _ *config.Config) {
		route.Get("/hello", func(*web.Request) *web.Response { return web.Text("hello") })
	})

	client.Get("/hello?token=abc").AssertOK()
	row := fake.wait(t, "GET /hello 200")
	if row["origin"] != "http" || row["trace_id"] == nil || row["span_id"] != nil {
		t.Errorf("row = %v", row)
	}
}
