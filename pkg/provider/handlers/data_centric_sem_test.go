package handlers

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.gatech.edu/faasedge/fecore/pkg/semaphore"
)

func dataCentricStore(t *testing.T) *FunctionStore {
	t.Helper()
	fs, err := InitFunctionStore(&memStorage{})
	if err != nil {
		t.Fatal(err)
	}
	fs.deployedFunctions["track"] = &Function{
		name:             "track",
		replicas:         1,
		deployedReplicas: 1,
		activeReplicas:   map[string]string{},
		idleReplicas:     map[string]string{"track-a": "10.0.0.9"},
		idleReplicasTs:   map[string]time.Time{},
	}
	return fs
}

func TestDataCentricWaitCancelsWhileSemaphoreIsMissing(t *testing.T) {
	name := fmt.Sprintf("/06c-cancel-%d", os.Getpid())
	_ = semaphore.Unlink(name)
	fs := dataCentricStore(t)
	resolver := NewInvokeResolver(nil, nil, fs)
	ctx, cancel := context.WithTimeout(context.Background(), 80*time.Millisecond)
	defer cancel()
	started := time.Now()
	_, _, _, err := resolver.Resolve("track", "req", nil, "vDAG1", "2", false, false, "wf+vDAG1+1+track+06c-cancel-"+fmt.Sprint(os.Getpid()), ctx)
	if err == nil || !strings.Contains(err.Error(), "canceled") {
		t.Fatalf("err=%v", err)
	}
	if time.Since(started) > 2*time.Second {
		t.Fatalf("missing semaphore wait ignored the deadline: %s", time.Since(started))
	}
}

func TestDataCentricWaitAcceptsADelayedSemaphore(t *testing.T) {
	pid := os.Getpid()
	name := fmt.Sprintf("/06c-delay-%d_vDAG1_1_sem", pid)
	_ = semaphore.Unlink(name)
	defer semaphore.Unlink(name)
	fs := dataCentricStore(t)
	resolver := NewInvokeResolver(nil, nil, fs)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	go func() {
		time.Sleep(80 * time.Millisecond)
		sem, err := semaphore.Open(name, semaphore.O_CREAT|semaphore.O_EXCL, 0666, 1)
		if err != nil {
			return
		}
		_ = sem.Close()
	}()
	address, _, _, err := resolver.Resolve("track", "req", nil, "vDAG1", "2", false, false, fmt.Sprintf("wf+vDAG1+1+track+06c-delay-%d", pid), ctx)
	if err != nil {
		t.Fatal(err)
	}
	if address.Host != "10.0.0.9:8080" {
		t.Fatalf("address %s", address.String())
	}
}

func TestDataCentricPermissionErrorIsNotAbsence(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root bypasses mode 0")
	}
	pid := os.Getpid()
	name := fmt.Sprintf("/06c-deny-%d_vDAG1_1_sem", pid)
	_ = semaphore.Unlink(name)
	sem, err := semaphore.Open(name, semaphore.O_CREAT|semaphore.O_EXCL, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	_ = sem.Close()
	defer semaphore.Unlink(name)
	fs := dataCentricStore(t)
	resolver := NewInvokeResolver(nil, nil, fs)
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	_, _, _, err = resolver.Resolve("track", "req", nil, "vDAG1", "2", false, false, fmt.Sprintf("wf+vDAG1+1+track+06c-deny-%d", pid), ctx)
	if err == nil || strings.Contains(err.Error(), "canceled") || strings.Contains(err.Error(), "not yet") {
		t.Fatalf("permission error was treated as a wait: %v", err)
	}
	if !strings.Contains(err.Error(), "failed to open semaphore") {
		t.Fatalf("err=%v", err)
	}
	if errors.Is(err, os.ErrNotExist) {
		t.Fatal("EACCES classified as absence")
	}
}
