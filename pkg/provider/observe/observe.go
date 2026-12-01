// Package observe buffers provider-monotonic request phases.
// It is off unless FECORE_TRACE is set. Emit never blocks.
package observe

import (
	"bufio"
	"context"
	"encoding/json"
	"os"
	"os/signal"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

type ctxKey struct{}

func With(ctx context.Context, rec *Record) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, ctxKey{}, rec)
}

func From(ctx context.Context) *Record {
	if ctx == nil {
		return nil
	}
	rec, _ := ctx.Value(ctxKey{}).(*Record)
	return rec
}

type Idle struct {
	Ahead    int
	Eligible int
	Sole     int
}

type Record struct {
	Schema        string `json:"schema"`
	ControllerID  string `json:"controller_id"`
	ProviderID    string `json:"provider_id"`
	Function      string `json:"function"`
	Workflow      string `json:"workflow"`
	VDAG          string `json:"vdag"`
	Seq           string `json:"seq"`
	Path          string `json:"path"`
	Container     string `json:"container"`
	ColdStart     bool   `json:"cold_start"`
	EligibleIdle  int    `json:"eligible_idle"`
	WaitersAhead  int    `json:"waiters_ahead"`
	SoleHolds     int    `json:"sole_holds"`
	Sleeps        int    `json:"resolver_sleeps"`
	SleepNS       int64  `json:"resolver_sleep_ns"`
	MaterializeN  int    `json:"materialize_n"`
	MaterializeNS int64  `json:"materialize_ns"`
	EnterNS       int64  `json:"enter_ns"`
	BodyNS        int64  `json:"body_read_ns"`
	BindNS        int64  `json:"binding_ns"`
	ClaimNS       int64  `json:"claim_ns"`
	DispatchNS    int64  `json:"dispatch_ns"`
	ResponseNS    int64  `json:"response_ns"`
	ReleaseNS     int64  `json:"release_ns"`
	SumNS         int64  `json:"disjoint_sum_ns"`
	ObserveNS     int64  `json:"observe_ns"`

	enter, body, bind, claimStart, claimEnd, dispatch, response, release time.Time
	finished                                                             bool
}

var (
	enabled atomic.Bool
	dropped atomic.Int64
	queued  atomic.Int64
	emitNS  atomic.Int64
	queue   = make(chan *Record, 65536)
	flushCh = make(chan struct{}, 1)
	epoch   = time.Now()
	idles   sync.Map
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
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGUSR1)
	go func() {
		for range sig {
			select {
			case flushCh <- struct{}{}:
			default:
			}
		}
	}()
}

func Enabled() bool { return enabled.Load() }

func New() *Record { return &Record{Schema: "provider-request-phase-v1"} }

func (r *Record) SetEnter(t time.Time)      { r.enter = t }
func (r *Record) SetBody(t time.Time)       { r.body = t }
func (r *Record) SetBind(t time.Time)       { r.bind = t }
func (r *Record) SetClaimStart(t time.Time) { r.claimStart = t }
func (r *Record) SetClaimEnd(t time.Time)   { r.claimEnd = t }
func (r *Record) SetDispatch(t time.Time)   { r.dispatch = t }
func (r *Record) SetResponse(t time.Time)   { r.response = t }
func (r *Record) SetRelease(t time.Time)    { r.release = t }
func (r *Record) AddSleep(d time.Duration) {
	r.Sleeps++
	r.SleepNS += int64(d)
}
func (r *Record) AddMaterialize(d time.Duration) {
	r.MaterializeN++
	r.MaterializeNS += int64(d)
}
func NoteIdle(id string, ahead, eligible, sole int) {
	if !enabled.Load() || id == "" {
		return
	}
	idles.Store(id, Idle{Ahead: ahead, Eligible: eligible, Sole: sole})
}
func TakeIdle(id string) (Idle, bool) {
	value, ok := idles.LoadAndDelete(id)
	if !ok {
		return Idle{}, false
	}
	idle, _ := value.(Idle)
	return idle, true
}

func span(a, b time.Time) int64 {
	if a.IsZero() || b.IsZero() {
		return 0
	}
	d := b.Sub(a)
	if d < 0 {
		return 0
	}
	return int64(d)
}

func (r *Record) Finish() {
	if r == nil || r.finished {
		return
	}
	started := time.Now()
	r.finished = true
	r.EnterNS = int64(r.enter.Sub(epoch))
	r.BodyNS = span(r.enter, r.body)
	r.BindNS = span(r.body, r.bind)
	r.ClaimNS = span(r.claimStart, r.claimEnd)
	// The gap from bind to claim start is planning before Resolve.
	plan := span(r.bind, r.claimStart)
	r.DispatchNS = span(r.claimEnd, r.dispatch)
	r.ResponseNS = span(r.dispatch, r.response)
	r.ReleaseNS = span(r.response, r.release)
	r.SumNS = r.BodyNS + r.BindNS + plan + r.ClaimNS + r.DispatchNS + r.ResponseNS + r.ReleaseNS
	r.ObserveNS = int64(time.Since(started))
}

func Emit(rec *Record) {
	if !enabled.Load() || rec == nil {
		return
	}
	rec.Finish()
	started := time.Now()
	select {
	case queue <- rec:
		queued.Add(1)
	default:
		dropped.Add(1)
	}
	emitNS.Add(int64(time.Since(started)))
}

func drain(file *os.File) {
	writer := bufio.NewWriterSize(file, 256*1024)
	tick := time.NewTicker(200 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case rec := <-queue:
			_ = json.NewEncoder(writer).Encode(rec)
		case <-tick.C:
			_ = writer.Flush()
		case <-flushCh:
			_ = json.NewEncoder(writer).Encode(map[string]any{
				"event": "provider_observer", "dropped": dropped.Load(), "queued": queued.Load(), "emit_ns": emitNS.Load(),
			})
			_ = writer.Flush()
		}
	}
}
