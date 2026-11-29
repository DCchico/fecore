package handlers

import (
	"os"
	"testing"
	"time"

	"github.gatech.edu/faasedge/fecore/pkg/semaphore"
)

func publishFrame(t *testing.T, vdag string, frame int, payload []byte) {
	t.Helper()
	h := NewStateProxyHandler()
	if err := h.writeSharedMemory("vt", vdag, frame, payload); err != nil {
		t.Fatal(err)
	}
	name := semName("vt", vdag, frame)
	sem, err := openSharedSemaphore(name, semaphore.O_CREAT, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := sem.Post(); err != nil {
		t.Fatal(err)
	}
	sem.Close()
	t.Cleanup(func() {
		_ = semaphore.Unlink(name)
		_ = os.Remove("/dev/shm/vt_" + vdag)
	})
}

func semName(state, vdag string, frame int) string {
	return "/" + state + "_" + vdag + "_" + itoa(frame) + "_sem"
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var b [8]byte
	i := len(b)
	for n > 0 {
		i--
		b[i] = byte('0' + n%10)
		n /= 10
	}
	return string(b[i:])
}

func TestRemoteGetReadyVersionHasNoReadinessWait(t *testing.T) {
	const vdag = "m2ready"
	payload := []byte("ready-object-v1")
	publishFrame(t, vdag, 0, payload)
	t.Cleanup(func() { _ = semaphore.Unlink(semName("vt", vdag, 1)) })
	h := NewStateProxyHandler()
	resp, err := h.handleGetState(&StateRequest{StateID: "vt", VDAGID: vdag, FrameID: 1, Op: "Get"})
	if err != nil || !resp.Success {
		t.Fatalf("get err=%v resp=%+v", err, resp)
	}
	if string(resp.Data) != string(payload) {
		t.Fatalf("bytes %q", resp.Data)
	}
	if resp.ReadyWaitS == nil || resp.ExistWaitS == nil || resp.ReadS == nil {
		t.Fatal("ready read did not measure the split")
	}
	if *resp.ReadyWaitS > 0.02 {
		t.Fatalf("already-posted version waited %.6f s", *resp.ReadyWaitS)
	}
}

func TestRemoteGetDelayedPublicationMeasuresReadinessWait(t *testing.T) {
	const vdag = "m2delay"
	payload := []byte("delayed-object-v1")
	h := NewStateProxyHandler()
	if err := h.writeSharedMemory("vt", vdag, 0, payload); err != nil {
		t.Fatal(err)
	}
	name := semName("vt", vdag, 0)
	sem, err := openSharedSemaphore(name, semaphore.O_CREAT, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		sem.Close()
		_ = semaphore.Unlink(name)
		_ = semaphore.Unlink(semName("vt", vdag, 1))
		_ = os.Remove("/dev/shm/vt_" + vdag)
	})
	done := make(chan StateResponse, 1)
	go func() {
		resp, err := h.handleGetState(&StateRequest{StateID: "vt", VDAGID: vdag, FrameID: 1, Op: "Get"})
		if err != nil {
			t.Errorf("get: %v", err)
		}
		done <- resp
	}()
	time.Sleep(40 * time.Millisecond)
	if err := sem.Post(); err != nil {
		t.Fatal(err)
	}
	resp := <-done
	if !resp.Success || string(resp.Data) != string(payload) {
		t.Fatalf("resp %+v", resp)
	}
	if resp.ReadyWaitS == nil || *resp.ReadyWaitS < 0.03 {
		t.Fatalf("delayed publication ready_wait_s=%v", resp.ReadyWaitS)
	}
	if resp.ReadS == nil {
		t.Fatal("read duration missing")
	}
}
