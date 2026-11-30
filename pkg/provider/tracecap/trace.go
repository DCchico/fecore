// Package tracecap records provider stage stamps off the request path.
// A full buffer drops the event. Enable with FECORE_TRACE.
package tracecap

import (
	"bufio"
	"encoding/json"
	"os"
	"sync/atomic"
	"time"
)

type Event struct {
	MonoNS    int64  `json:"mono_ns"`
	Event     string `json:"event"`
	Request   string `json:"request,omitempty"`
	Workflow  string `json:"workflow,omitempty"`
	VDAG      string `json:"vdag,omitempty"`
	Seq       string `json:"seq,omitempty"`
	Container string `json:"container,omitempty"`
	IP        string `json:"ip,omitempty"`
}

var (
	base    = time.Now()
	queue   = make(chan Event, 65536)
	dropped atomic.Int64
	enabled atomic.Bool
)

func init() {
	path := os.Getenv("FECORE_TRACE")
	if path == "" {
		return
	}
	file, err := os.OpenFile(path, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0644)
	if err != nil {
		return
	}
	enabled.Store(true)
	go drain(file)
}

func Emit(event, request, workflow, vdag, seq, container, ip string) {
	if !enabled.Load() {
		return
	}
	item := Event{MonoNS: int64(time.Since(base)), Event: event, Request: request, Workflow: workflow, VDAG: vdag, Seq: seq, Container: container, IP: ip}
	select {
	case queue <- item:
	default:
		dropped.Add(1)
	}
}

func Dropped() int64 { return dropped.Load() }

func drain(file *os.File) {
	writer := bufio.NewWriterSize(file, 64*1024)
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	var reported int64
	for {
		select {
		case event := <-queue:
			_ = json.NewEncoder(writer).Encode(event)
		case <-tick.C:
			_ = writer.Flush()
			current := dropped.Load()
			if current != reported {
				reported = current
				_ = json.NewEncoder(writer).Encode(map[string]any{"event": "trace_dropped", "n": current, "mono_ns": int64(time.Since(base))})
				_ = writer.Flush()
			}
		}
	}
}
