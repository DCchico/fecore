package tracecap

import (
	"testing"
	"time"
)

func TestFullBufferDropsWithoutBlocking(t *testing.T) {
	enabled.Store(true)
	defer enabled.Store(false)
	start := time.Now()
	for i := 0; i < 100000; i++ {
		Emit("probe", "req", "", "", "", "", "")
	}
	if time.Since(start) > 2*time.Second {
		t.Fatal("emit blocked on a full trace buffer")
	}
	if Dropped() == 0 && len(queue) < cap(queue) {
		t.Fatal("expected either a full buffer or dropped events")
	}
}
