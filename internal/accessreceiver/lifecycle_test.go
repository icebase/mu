package accessreceiver

// Process-level tests: the real mu-access-receiver binary is built and run
// with a file configuration, like a standalone deployment.

import (
	"bytes"
	"context"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

func buildBinary(t *testing.T) string {
	t.Helper()
	if testing.Short() {
		t.Skip("skipping the process-level test in -short mode")
	}
	bin := filepath.Join(t.TempDir(), "mu-access-receiver")
	cmd := exec.Command("go", "build", "-o", bin, "github.com/icebase/mu/cmd/mu-access-receiver")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("go build: %v\n%s", err, out)
	}
	return bin
}

func freeAddr(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = l.Close() }()
	return l.Addr().String()
}

func writeConfig(t *testing.T, httpAddr, adminAddr, chAddr, database string) string {
	t.Helper()
	cfg := fmt.Sprintf(`
server:
  http:
    addr: %q
  admin:
    addr: %q
log:
  level: info
  format: json
access:
  ingest_token_env: LIFECYCLE_INGEST_TOKEN
  query_token_env: LIFECYCLE_QUERY_TOKEN
  log_timezone: Asia/Shanghai
  node:
    map:
      hk-1: hk-1
  clickhouse:
    addr: [%q]
    database: %s
    dial_timeout: 2s
    auto_create_schema: true
    event_retention_days: 3650
    delivery_retention_days: 3650
`, httpAddr, adminAddr, chAddr, database)
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// syncBuffer is a goroutine-safe log capture.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func startBinary(t *testing.T, bin, cfgPath string) (*exec.Cmd, *syncBuffer, chan error) {
	t.Helper()
	cmd := exec.Command(bin)
	cmd.Env = append(os.Environ(),
		"BUTTERFLY_CONFIG_TYPE=file",
		"BUTTERFLY_CONFIG_FILE_PATH="+cfgPath,
		"BUTTERFLY_TRACING_DISABLE=true",
		"LIFECYCLE_INGEST_TOKEN="+testIngestToken,
		"LIFECYCLE_QUERY_TOKEN="+testQueryToken,
	)
	out := &syncBuffer{}
	cmd.Stdout, cmd.Stderr = out, out
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	t.Cleanup(func() {
		if cmd.ProcessState == nil {
			_ = cmd.Process.Kill()
		}
	})
	return cmd, out, done
}

func TestLifecycleStartupFailureIsClean(t *testing.T) {
	bin := buildBinary(t)
	// ClickHouse is unreachable: the service must refuse to start, not hang or panic-loop.
	cfg := writeConfig(t, freeAddr(t), freeAddr(t), "127.0.0.1:1", "default")
	_, out, done := startBinary(t, bin, cfg)
	select {
	case err := <-done:
		if err == nil {
			t.Fatalf("expected a non-zero exit\n%s", out)
		}
	case <-time.After(30 * time.Second):
		t.Fatalf("service did not exit\n%s", out)
	}
	for _, secret := range []string{testIngestToken, testQueryToken} {
		if strings.Contains(out.String(), secret) {
			t.Fatal("a token was written to the log")
		}
	}
}

func TestLifecycleStartServeStop(t *testing.T) {
	e := newCHEnv(t) // skips unless a ClickHouse server is configured
	bin := buildBinary(t)
	httpAddr, adminAddr := freeAddr(t), freeAddr(t)
	cfg := writeConfig(t, httpAddr, adminAddr, os.Getenv(chAddrEnv), e.db)
	cmd, out, done := startBinary(t, bin, cfg)

	ready := false
	for deadline := time.Now().Add(30 * time.Second); time.Now().Before(deadline); time.Sleep(200 * time.Millisecond) {
		resp, err := http.Get("http://" + adminAddr + "/readyz")
		if err == nil {
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				ready = true
				break
			}
		}
	}
	if !ready {
		t.Fatalf("service never became ready\n%s", out)
	}

	req, _ := http.NewRequestWithContext(context.Background(), http.MethodPost, "http://"+httpAddr+WebhookPath,
		strings.NewReader(`{"streams":[{"stream":{"node_id":"hk-1"},"values":[["1796198400000000001","`+accessLineSample+`"]]}]}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+testIngestToken)
	req.Header.Set(IdempotencyHeader, "lifecycle-1")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("webhook status = %d\n%s", resp.StatusCode, out)
	}
	if e.rows(t) != 1 {
		t.Fatalf("rows = %d", e.rows(t))
	}

	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("service exited with %v\n%s", err, out)
		}
	case <-time.After(30 * time.Second):
		t.Fatalf("service did not stop on SIGTERM\n%s", out)
	}
	for _, secret := range []string{testIngestToken, testQueryToken} {
		if strings.Contains(out.String(), secret) {
			t.Fatal("a token was written to the log")
		}
	}
}
