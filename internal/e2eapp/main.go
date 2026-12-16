// Command e2eapp is the smallest Laravel Go application with the agent, run by
// the end-to-end test as a real process.
package main

import (
	"log/slog"

	owlogs "github.com/skeylup/owlogs-agent-go"

	"go.laravel.com"
	"go.laravel.com/config"
	"go.laravel.com/routing"
	"go.laravel.com/web"
)

func main() {
	laravel.Run(laravel.Options{
		Packages:       []laravel.Package{owlogs.New()},
		TracerProvider: owlogs.TracerProvider(nil),
		Routes: laravel.Routes{Web: func(route *routing.Router, _ *config.Config) {
			route.Get("/hello", func(r *web.Request) *web.Response {
				slog.InfoContext(r.Context(), "hello from the app", "password", "hunter2")

				return web.Text("hello")
			})
		}},
	})
}
