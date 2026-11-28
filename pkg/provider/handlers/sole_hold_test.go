package handlers

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestSoleHoldFromRequestIgnoresNonDirectAndForeignBodies(t *testing.T) {
	body := []byte(`{"state_key":"user-1-home_timeline","state_type":"home_timeline","namespace":"user:1","seq":1}`)
	if _, ok := SoleHoldFromRequest(body, "shared_memory"); ok {
		t.Fatal("a shared-memory placement is not a sole-copy hold")
	}
	if _, ok := SoleHoldFromRequest([]byte(`{"op":"track"}`), "direct"); ok {
		t.Fatal("a direct call without a timeline identity is not a sole-copy hold")
	}
	hold, ok := SoleHoldFromRequest(body, "direct")
	if !ok || hold.StateKey != "user-1-home_timeline" || hold.Namespace != "user:1" || hold.Seq != 1 {
		t.Fatalf("hold %+v ok=%t", hold, ok)
	}
}

func TestMaterializeRequiresPublication(t *testing.T) {
	if materializeSucceeded([]byte(`{"ok":true,"access":"direct","publish_bytes":0}`)) {
		t.Fatal("a direct response with no publication must keep the reservation")
	}
	if !materializeSucceeded([]byte(`{"ok":true,"access":"shared_memory","publish_bytes":12}`)) {
		t.Fatal("a shared-memory publication must release the reservation")
	}
}

func TestMaterializeSoleCopyPostsAReadOfTheHeldKey(t *testing.T) {
	var got []byte
	var location, dependent string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got, _ = io.ReadAll(r.Body)
		location = r.Header.Get("state-location")
		dependent = r.Header.Get("dependent-state-location")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true,"access":"shared_memory","publish_bytes":20}`))
	}))
	defer server.Close()
	hold := SoleHold{
		IP:        server.Listener.Addr().String(),
		StateKey:  "user-566-home_timeline",
		StateType: "home_timeline",
		Namespace: "user:566",
		Seq:       1,
	}
	if !MaterializeSoleCopy(context.Background(), hold) {
		t.Fatal("publication was not accepted")
	}
	text := string(got)
	if !strings.Contains(text, `"state_key":"user-566-home_timeline"`) || !strings.Contains(text, `"op":"read_home"`) {
		t.Fatalf("body %s", text)
	}
	if location != "shared_memory" || dependent != "direct" {
		t.Fatalf("headers location=%s dependent=%s", location, dependent)
	}
}

func TestReservedBudgetMaterializesOneSoleCopy(t *testing.T) {
	fs := newTimelineBudgetStore(t)
	fs.dependentContainers = []string{"10.0.0.9"}
	fs.NoteSoleHold(SoleHold{IP: "10.0.0.9", StateKey: "user-566-home_timeline", StateType: "home_timeline", Namespace: "user:566", Seq: 1, Keep: true})
	resolver := NewInvokeResolver(nil, nil, fs)
	var got SoleHold
	resolver.materializeFn = func(ctx context.Context, hold SoleHold) bool {
		got = hold
		return true
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	address, _, _, err := resolver.Resolve("timeline", "req", nil, "user-197-user_timeline", "1", false, false, "", ctx)
	if err != nil {
		t.Fatal(err)
	}
	if got.StateKey != "user-566-home_timeline" || got.IP != "10.0.0.9" {
		t.Fatalf("materialized %+v", got)
	}
	if address.Host != "10.0.0.9:8080" {
		t.Fatalf("address %s", address.String())
	}
	if contains(fs.dependentContainers, "10.0.0.9") {
		t.Fatal("published object stayed reserved")
	}
}

func TestFailedMaterializeKeepsTheReservation(t *testing.T) {
	fs := newTimelineBudgetStore(t)
	fs.dependentContainers = []string{"10.0.0.9"}
	fs.NoteSoleHold(SoleHold{IP: "10.0.0.9", StateKey: "user-250-home_timeline", StateType: "home_timeline", Namespace: "user:250", Seq: 0, Keep: true})
	resolver := NewInvokeResolver(nil, nil, fs)
	resolver.materializeFn = func(ctx context.Context, hold SoleHold) bool { return false }
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
	defer cancel()
	_, _, _, err := resolver.Resolve("timeline", "req", nil, "user-197-user_timeline", "1", false, false, "", ctx)
	if err == nil {
		t.Fatal("expected the wait to stop on cancel")
	}
	if !contains(fs.dependentContainers, "10.0.0.9") {
		t.Fatal("failed publication released the sole copy")
	}
	if _, ok := fs.soleHolds["10.0.0.9"]; !ok {
		t.Fatal("failed publication forgot the held key")
	}
}

func newTimelineBudgetStore(t *testing.T) *FunctionStore {
	t.Helper()
	fs, err := InitFunctionStore(&memStorage{})
	if err != nil {
		t.Fatal(err)
	}
	fs.deployedFunctions["timeline"] = &Function{
		name:             "timeline",
		replicas:         1,
		deployedReplicas: 1,
		activeReplicas:   map[string]string{},
		idleReplicas:     map[string]string{"timeline-a": "10.0.0.9"},
		idleReplicasTs:   map[string]time.Time{},
	}
	return fs
}
