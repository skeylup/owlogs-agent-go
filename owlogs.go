// Package owlogs ships the logs of a Laravel Go application to Owlogs.
//
// Register it in the application's packages:
//
//	Packages: []laravel.Package{owlogs.New()},
//
// and set OWLOGS_API_KEY. Without a key the package does nothing.
package owlogs

import (
	"log/slog"
	"runtime/debug"
	"strings"
	"time"

	"go.laravel.com"
	"go.laravel.com/config"
	"go.laravel.com/queue"
	"go.laravel.com/schedule"
	"go.laravel.com/web"
)

// Version is sent in the User-Agent of every batch.
const Version = "0.4.0"

const (
	defaultIngestURL = "https://www.owlogs.com/api/owlogs/ingest"
	maxBatchRows     = 500
	shaLength        = 8
)

// settings is what the OWLOGS_* variables say. rulesURL is where the
// workspace's interception rules are fetched, empty when they are off.
type settings struct {
	apiKey, url         string
	rulesURL            string
	appName             string
	appEnv              string
	appURL              string
	gitSHA              string
	minLevel            slog.Level
	batchSize           int
	maxRows             int
	interval            time.Duration
	timeout             time.Duration
	slowQuery           time.Duration
	httpMinStatus       int
	logRoutes           bool
	logJobs             bool
	logJobReleases      bool
	logJobTimeouts      bool
	logEvents           bool
	ignoredEvents       []string
	validationFailed    bool
	validationMessages  bool
	memoryTracking      bool
	leakThresholdMB     int
	bootSkipMB          int
	logOutgoingFailures bool
	ignoredPaths        []string
	redactKeys          []string
	redactBuiltin       bool
	redactValues        bool
	sampling            map[string]float64
	// syncConnections are the queue connections of the sync driver.
	syncConnections map[string]bool
}

// New returns the package to list in laravel.Options.Packages.
func New() laravel.Package { return pkg{} }

type pkg struct{}

// Register reads the OWLOGS_* settings and hooks the agent into the application.
func (pkg) Register(app *laravel.Registrar) error {
	env, cfg := app.Env(), app.Config()
	s := readSettings(env, cfg)
	if !env.Bool("OWLOGS_ENABLED", true) || s.apiKey == "" {
		replaceRegistered(nil)

		return nil
	}

	a := newAgent(s)
	replaceRegistered(a)
	app.LogHandler(func(next slog.Handler) slog.Handler { return &handler{next: next, agent: a} })
	app.Middleware(func(m *laravel.Middleware) {
		m.Global.Prepend(&requestMiddleware{agent: a})
		m.Web.Append(routeMiddleware{agent: a})
		m.API.Append(routeMiddleware{agent: a})
	})
	if s.validationFailed {
		app.Errors(web.Errors{Respond: a.validationFailed})
	}
	// Also without OWLOGS_AUTO_JOBS: it ends the job's measures.
	app.Listeners(laravel.Listen[queue.JobProcessed](a.jobProcessed))
	app.Listeners(laravel.Listen[schedule.TaskStarting](a.taskStarting))
	if s.logJobs {
		app.Listeners(laravel.Listen[queue.JobFailed](a.jobFailed))
	}

	if s.logEvents {
		app.Listeners(laravel.ListenAtDispatch[any](a.eventDispatched))
	}

	return nil
}

// replaceRegistered swaps the agent the spans report to, and ends what the
// previous one did in the background.
func replaceRegistered(a *agent) {
	if previous := registered.Swap(a); previous != nil {
		previous.close()
	}
}

func readSettings(env *config.Env, cfg *config.Config) settings {
	s := settings{
		apiKey:              env.String("OWLOGS_API_KEY", ""),
		url:                 env.String("OWLOGS_INGEST_URL", defaultIngestURL),
		appName:             cfg.App.Name,
		appEnv:              string(cfg.App.Env),
		appURL:              cfg.App.URL,
		gitSHA:              env.String("OWLOGS_GIT_SHA", buildRevision()),
		minLevel:            parseLevel(env.String("OWLOGS_LEVEL", "info")),
		batchSize:           min(max(env.Int("OWLOGS_BATCH_SIZE", 50), 1), maxBatchRows),
		maxRows:             max(env.Int("OWLOGS_BUFFER_MAX_ROWS", 5000), 1),
		interval:            time.Duration(max(env.Int("OWLOGS_FLUSH_INTERVAL_MS", 2000), 10)) * time.Millisecond,
		timeout:             time.Duration(max(env.Int("OWLOGS_TIMEOUT", 10), 1)) * time.Second,
		slowQuery:           time.Duration(env.Int("OWLOGS_SLOW_QUERY_MS", 500)) * time.Millisecond,
		httpMinStatus:       env.Int("OWLOGS_HTTP_RESPONSE_MIN_STATUS", 400),
		logRoutes:           env.Bool("OWLOGS_AUTO_ROUTE_MATCHED", true),
		logJobs:             env.Bool("OWLOGS_AUTO_JOBS", true),
		logJobReleases:      env.Bool("OWLOGS_AUTO_JOB_RELEASED_AFTER_EXCEPTION", true),
		logJobTimeouts:      env.Bool("OWLOGS_AUTO_JOB_TIMED_OUT", true),
		logEvents:           env.Bool("OWLOGS_AUTO_EVENT_DISPATCH", false),
		ignoredEvents:       list(env.String("OWLOGS_IGNORED_EVENTS", "")),
		validationFailed:    env.Bool("OWLOGS_AUTO_VALIDATION_FAILED", true),
		validationMessages:  env.Bool("OWLOGS_AUTO_VALIDATION_MESSAGES", true),
		memoryTracking:      env.Bool("OWLOGS_MEMORY_TRACKING", false),
		leakThresholdMB:     max(env.Int("OWLOGS_LEAK_THRESHOLD_MB", 5), 1),
		bootSkipMB:          max(env.Int("OWLOGS_BOOT_SKIP_MB", 0), 0),
		logOutgoingFailures: env.Bool("OWLOGS_AUTO_HTTP_CLIENT", true),
		ignoredPaths:        list(env.String("OWLOGS_IGNORED_PATHS", "")),
		redactKeys:          list(env.String("OWLOGS_REDACT_KEYS", "")),
		redactBuiltin:       env.Bool("OWLOGS_REDACT_BUILTIN", true),
		redactValues:        env.Bool("OWLOGS_REDACT_VALUES", true),
		sampling:            map[string]float64{},
		syncConnections:     map[string]bool{},
	}
	if env.Bool("OWLOGS_RULES", true) {
		s.rulesURL = rulesURLFrom(s.url)
		if custom := strings.TrimSpace(env.String("OWLOGS_RULES_URL", "")); custom != "" {
			s.rulesURL = validRulesURL(custom)
		}
	}
	for name, connection := range cfg.Queue.Connections {
		if connection.Driver == "sync" {
			s.syncConnections[name] = true
		}
	}
	for _, name := range levelNames {
		if rate, ok := parseRate(env.String("OWLOGS_SAMPLE_"+name, "")); ok {
			s.sampling[name] = rate
		}
	}

	return s
}

func list(value string) []string {
	var out []string
	for _, item := range strings.Split(value, ",") {
		if item = strings.TrimSpace(item); item != "" {
			out = append(out, item)
		}
	}

	return out
}

// buildRevision is the commit the binary was built from, when Go recorded it.
func buildRevision() string {
	info, ok := debug.ReadBuildInfo()
	if !ok {
		return ""
	}
	for _, setting := range info.Settings {
		if setting.Key == "vcs.revision" {
			return setting.Value[:min(len(setting.Value), shaLength)]
		}
	}

	return ""
}
