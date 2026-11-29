package proxy

import (
	"context"
	"encoding/json"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.gatech.edu/faasedge/fecore/pkg/provider/handlers"
)

func TestWarmCallSample(t *testing.T) {
	if conn, err := net.DialTimeout("tcp", "127.0.0.1:8080", 50*time.Millisecond); err == nil {
		_ = conn.Close()
		t.Skip("port 8080 is already accepting")
	}
	if conn, err := net.DialTimeout("tcp", "127.0.0.1:5000", 50*time.Millisecond); err == nil {
		_ = conn.Close()
		t.Skip("port 5000 is already accepting")
	}
	cmd := exec.Command("python3", "/mnt/localwork/clemson-328306/evidence/prompt-06i/repro/server.py", "plain", "8080")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = cmd.Process.Kill()
		_, _ = cmd.Process.Wait()
	}()
	waitForLocalAccept(t, "127.0.0.1:8080")
	addr := url.URL{Host: "127.0.0.1:8080"}
	uncached := make([]float64, 0, 10)
	for i := 0; i < 10; i++ {
		name := "sample-" + string(rune('a'+i))
		fs := handlers.NewActiveReplicaStore("fn", name, "127.0.0.1")
		start := time.Now()
		ready, _ := readyForCall(context.Background(), fs, addr)
		elapsed := float64(time.Since(start).Microseconds()) / 1000
		if !ready {
			t.Fatalf("uncached call %d was not ready", i)
		}
		uncached = append(uncached, elapsed)
	}
	fs := handlers.NewActiveReplicaStore("fn", "sample-warm", "127.0.0.1")
	start := time.Now()
	ready, _ := readyForCall(context.Background(), fs, addr)
	first := float64(time.Since(start).Microseconds()) / 1000
	if !ready {
		t.Fatal("first warm-container call was not ready")
	}
	cached := make([]float64, 0, 20)
	for i := 0; i < 20; i++ {
		start = time.Now()
		ready, _ = readyForCall(context.Background(), fs, addr)
		elapsed := float64(time.Since(start).Microseconds()) / 1000
		if !ready {
			t.Fatal("cached call was not ready")
		}
		cached = append(cached, elapsed)
	}
	report := map[string]any{
		"server":                 "python ThreadingHTTPServer without TCP_NODELAY, keep-alive client",
		"uncached_every_call_ms": uncached,
		"uncached_mean_ms":       meanOf(uncached),
		"first_call_ms":          first,
		"cached_ms":              cached,
		"cached_mean_ms":         meanOf(cached),
		"policy":                 "one successful readiness check per container name; later warm calls do not repeat it",
	}
	dir := "/mnt/localwork/clemson-328306/evidence/prompt-06i"
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	body, _ := json.MarshalIndent(report, "", "  ")
	if err := os.WriteFile(filepath.Join(dir, "WARM-CALL-SAMPLE.json"), append(body, '\n'), 0o644); err != nil {
		t.Fatal(err)
	}
	if meanOf(cached) > 5 {
		t.Fatalf("cached warm calls still took %.3f ms", meanOf(cached))
	}
}

func meanOf(values []float64) float64 {
	sum := 0.0
	for _, value := range values {
		sum += value
	}
	return sum / float64(len(values))
}
