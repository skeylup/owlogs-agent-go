package owlogs_test

import (
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"syscall"
	"testing"
	"time"
)

// The application runs as in production: built, served, then stopped with
// SIGTERM. The long flush interval leaves only the shutdown to send the rows.
func TestAServedApplicationSendsItsLogsWhenItStops(t *testing.T) {
	if testing.Short() {
		t.Skip("builds and runs a server")
	}
	fake := newFake(t)
	binary := filepath.Join(t.TempDir(), "app")
	build := []string{"build", "-o", binary}
	if runtime.GOOS == "darwin" {
		build = append(build, "-ldflags=-linkmode=external")
	}
	if out, err := exec.Command("go", append(build, "./internal/e2eapp")...).CombinedOutput(); err != nil {
		t.Fatalf("build: %v\n%s", err, out)
	}

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := listener.Addr().String()
	listener.Close()
	_, port, _ := net.SplitHostPort(address)

	app := exec.Command(binary, "serve")
	app.Dir = t.TempDir()
	app.Env = append(os.Environ(),
		"APP_ENV=production", "APP_URL=http://"+address, "APP_KEY=base64:MDEyMzQ1Njc4OWFiY2RlZjAxMjM0NTY3ODlhYmNkZWY=",
		"SERVER_HOST=127.0.0.1", "SERVER_PORT="+port, "PORT="+port, "DB_CONNECTION=",
		"SESSION_DRIVER=memory", "CACHE_STORE=memory", "QUEUE_CONNECTION=sync",
		"OWLOGS_API_KEY=test-key", "OWLOGS_INGEST_URL="+fake.URL, "OWLOGS_FLUSH_INTERVAL_MS=600000",
	)
	output, err := os.Create(filepath.Join(app.Dir, "output.log"))
	if err != nil {
		t.Fatal(err)
	}
	defer output.Close()
	app.Stdout, app.Stderr = output, output
	if err := app.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = app.Process.Kill() }()

	served := false
	for deadline := time.Now().Add(10 * time.Second); !served && time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		if res, err := http.Get("http://" + address + "/hello?token=abc"); err == nil {
			served = res.StatusCode == http.StatusOK
			res.Body.Close()
		}
	}
	if !served {
		printed, _ := os.ReadFile(output.Name())
		t.Fatalf("the application did not serve: %s", printed)
	}
	if rows := fake.received(); len(rows) != 0 {
		t.Fatalf("sent before the shutdown: %v", rows)
	}
	if err := app.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	_ = app.Wait()

	row := fake.wait(t, "hello from the app")
	if row["origin"] != "http" || row["uri"] != "GET /hello?token=********" {
		t.Errorf("row = %v", row)
	}
	if row["context"].(map[string]any)["password"] != "********" {
		t.Errorf("context = %v", row["context"])
	}
}
