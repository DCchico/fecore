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
		_, _ = w.Write([]byte(`{"ok":true,"access":"shared_memory","publish_bytes":20,"version":1}`))
	}))
	defer server.Close()
	hold := SoleHold{
		IP:        server.Listener.Addr().String(),
		StateKey:  "user-566-home_timeline",
		StateType: "home_timeline",
		Namespace: "user:566",
		Seq:       1,
	}
	outcome := MaterializeSoleCopy(context.Background(), hold)
	if outcome.Status != "published" || outcome.Version != 1 {
		t.Fatalf("outcome %+v", outcome)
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
	resolver.materializeFn = func(ctx context.Context, hold SoleHold) PublicationOutcome {
		got = hold
		return PublicationOutcome{Status: "published", Version: hold.Seq}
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
	resolver.materializeFn = func(ctx context.Context, hold SoleHold) PublicationOutcome {
		return PublicationOutcome{Status: "failed"}
	}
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

func TestReviewMaterializationIsExclusiveWithDependentClaim(t *testing.T) {
	fs := newTimelineBudgetStore(t)
	ip := "10.0.0.9"
	fs.RecordInvocationDetails("timeline", "user-566-home_timeline", "1", ip, false, true)
	fs.NoteSoleHold(SoleHold{IP: ip, StateKey: "user-566-home_timeline", StateType: "home_timeline", Namespace: "user:566", Seq: 1, Keep: true})
	if _, ok := fs.NextIdleSoleHold("timeline"); !ok {
		t.Fatal("test setup: no publication selected")
	}
	got, running := fs.GetInvocationDetails("timeline", "user-566-home_timeline", "1")
	if got == ip && !running {
		t.Fatal("normal dependent claimed the container while pressure publication still owns it")
	}
}

func TestStalePublicationLeaseCannotReleaseNewerHold(t *testing.T) {
	fs := newTimelineBudgetStore(t)
	ip := "10.0.0.9"
	fs.RecordInvocationDetails("timeline", "user-566-home_timeline", "1", ip, false, true)
	fs.NoteSoleHold(SoleHold{IP: ip, StateKey: "user-566-home_timeline", StateType: "home_timeline", Namespace: "user:566", Seq: 1, Keep: true})
	old, ok := fs.NextIdleSoleHold("timeline")
	if !ok {
		t.Fatal("test setup")
	}
	if transition := fs.CompleteSolePublication(old, "published", old.Seq); transition != "released" {
		t.Fatalf("first publication %s", transition)
	}
	fs.NoteSoleHold(SoleHold{IP: ip, StateKey: "user-566-home_timeline", StateType: "home_timeline", Namespace: "user:566", Seq: 2, Keep: true})
	if transition := fs.CompleteSolePublication(old, "published", old.Seq); transition != "stale" {
		t.Fatalf("old acknowledgement %s", transition)
	}
	if !contains(fs.dependentContainers, ip) {
		t.Fatal("old publication removed the newer reservation")
	}
	if fs.soleHolds[ip].Seq != 2 {
		t.Fatalf("hold %+v", fs.soleHolds[ip])
	}
}

func TestReplacementGenerationBlocksOldLease(t *testing.T) {
	fs := newTimelineBudgetStore(t)
	ip := "10.0.0.9"
	fs.NoteSoleHold(SoleHold{IP: ip, StateKey: "user-250-home_timeline", StateType: "home_timeline", Namespace: "user:250", Seq: 1, Keep: true})
	old, ok := fs.NextIdleSoleHold("timeline")
	if !ok {
		t.Fatal("test setup")
	}
	fs.ReplaceContainer(ip, "timeline-b")
	if transition := fs.CompleteSolePublication(old, "published", old.Seq); transition != "stale" {
		t.Fatalf("replaced container accepted %s", transition)
	}
}

func TestReviewAlreadyPublishedReadCannotPinWholeBudget(t *testing.T) {
	body := []byte(`{"op":"read_home","state_key":"user-2-home_timeline","state_type":"home_timeline","namespace":"user:2","seq":0}`)
	if _, ok := SoleHoldFromRequest(body, "direct"); ok {
		t.Fatal("an already-published read must not create a sole-copy hold")
	}
}

func TestDirtyInheritedReadStaysProtected(t *testing.T) {
	fs := newTimelineBudgetStore(t)
	ip := "10.0.0.9"
	fs.NoteSoleHold(SoleHold{IP: ip, StateKey: "user-2-home_timeline", StateType: "home_timeline", Namespace: "user:2", Seq: 1, Keep: true})
	if _, ok := SoleHoldFromRequest([]byte(`{"op":"read_home","state_key":"user-2-home_timeline","state_type":"home_timeline","namespace":"user:2","seq":0}`), "direct"); ok {
		t.Fatal("the read replaced the write hold")
	}
	if fs.soleHolds[ip].Seq != 1 || !contains(fs.dependentContainers, ip) {
		t.Fatal("dirty read dropped the write reservation")
	}
}

func TestUnknownPublicationIsNotReturnedToIdle(t *testing.T) {
	fs := newTimelineBudgetStore(t)
	ip := "10.0.0.9"
	fs.NoteSoleHold(SoleHold{IP: ip, StateKey: "user-566-home_timeline", StateType: "home_timeline", Namespace: "user:566", Seq: 1, Keep: true})
	lease, ok := fs.NextIdleSoleHold("timeline")
	if !ok {
		t.Fatal("test setup")
	}
	if transition := fs.CompleteSolePublication(lease, "unknown", 0); transition != "quarantined" {
		t.Fatalf("transition %s", transition)
	}
	if _, again := fs.NextIdleSoleHold("timeline"); again {
		t.Fatal("ambiguous owner was published again")
	}
	if len(fs.deployedFunctions["timeline"].idleReplicas) != 0 || len(fs.deployedFunctions["timeline"].activeReplicas) != 0 {
		t.Fatal("unknown owner was counted idle or left active")
	}
	if fs.soleHolds[ip].StateKey == "" {
		t.Fatal("quarantine dropped the sole copy")
	}
}

func TestSecondKeySurvivesPublicationOfTheFirst(t *testing.T) {
	fs := newTimelineBudgetStore(t)
	ip := "10.0.0.9"
	fs.NoteSoleHold(SoleHold{IP: ip, StateKey: "user-1-home_timeline", StateType: "home_timeline", Namespace: "user:1", Seq: 1, Keep: true})
	fs.NoteSoleHold(SoleHold{IP: ip, StateKey: "user-2-user_timeline", StateType: "user_timeline", Namespace: "user:2", Seq: 1, Keep: true})
	lease, ok := fs.NextIdleSoleHold("timeline")
	if !ok || lease.StateKey != "user-1-home_timeline" {
		t.Fatalf("lease %+v", lease)
	}
	if transition := fs.CompleteSolePublication(lease, "published", 1); transition != "released" {
		t.Fatalf("transition %s", transition)
	}
	if !contains(fs.dependentContainers, ip) {
		t.Fatal("second sole copy was released with the first")
	}
	if fs.soleHolds[ip].StateKey != "user-2-user_timeline" {
		t.Fatalf("remaining %+v", fs.soleHolds[ip])
	}
}

func TestReviewTrackFirstDirectReuseKeepsSoleCopyReserved(t *testing.T) {
	fs, err := InitFunctionStore(&memStorage{})
	if err != nil {
		t.Fatal(err)
	}
	ip := "10.0.0.9"
	fs.deployedFunctions["track"] = &Function{name: "track", replicas: 1, deployedReplicas: 1, activeReplicas: map[string]string{}, idleReplicas: map[string]string{"track-a": ip}, idleReplicasTs: map[string]time.Time{}}
	fs.RecordInvocationDetails("track", "camera-A", "1", ip, false, false)
	got, running := fs.GetInvocationDetails("track", "camera-A", "1")
	if got != ip || running {
		t.Fatal("setup: direct consumer could not claim producer")
	}
	fs.RecordInvocationDetails("track", "camera-A", "2", ip, false, false)
	if err := fs.ReleaseReplica("track", ip, "consumer", "camera-A", "2"); err != nil {
		t.Fatal(err)
	}
	_, _, claimed, err := fs.GetIdleReplicaAtomic("track", "unrelated-camera")
	if err != nil {
		t.Fatal(err)
	}
	if claimed {
		t.Fatal("unrelated camera claimed the container holding Track's new direct-only state")
	}
}

func TestTrackDirectWritesStayReservedThroughResolver(t *testing.T) {
	fs, err := InitFunctionStore(&memStorage{})
	if err != nil {
		t.Fatal(err)
	}
	ip := "10.0.0.9"
	fs.deployedFunctions["track"] = &Function{name: "track", replicas: 1, deployedReplicas: 1, activeReplicas: map[string]string{}, idleReplicas: map[string]string{"track-a": ip}, idleReplicasTs: map[string]time.Time{}}
	// Shared-memory producer: no dirty hold and no reservation.
	fs.RecordInvocationDetails("track", "camera-A", "1", ip, false, false)
	resolver := NewInvokeResolver(nil, nil, fs)
	// Proxy direct->direct supplies release=false and reserve=false. Track is
	// not a Social read, so the context does not skip the generic reservation.
	for _, seq := range []string{"2", "3"} {
		prev := "1"
		if seq == "3" {
			prev = "2"
		}
		if _, _, _, err := resolver.Resolve("track", "write-"+seq, []DependencyInfo{{SenderVDAG: "camera-A", SenderSeq: prev}}, "camera-A", seq, false, false, "", context.Background()); err != nil {
			t.Fatal(err)
		}
		if err := fs.ReleaseReplica("track", ip, "write-"+seq, "camera-A", seq); err != nil {
			t.Fatal(err)
		}
		_, _, claimed, err := fs.GetIdleReplicaAtomic("track", "unrelated")
		if err != nil {
			t.Fatal(err)
		}
		if claimed {
			t.Fatalf("unrelated camera claimed the container after direct seq %s", seq)
		}
	}
}

func TestSocialReadThroughResolverDoesNotPinPublishedState(t *testing.T) {
	fs, err := InitFunctionStore(&memStorage{})
	if err != nil {
		t.Fatal(err)
	}
	ip := "10.0.0.9"
	fs.deployedFunctions["timeline"] = &Function{name: "timeline", replicas: 1, deployedReplicas: 1, activeReplicas: map[string]string{}, idleReplicas: map[string]string{"timeline-a": ip}, idleReplicasTs: map[string]time.Time{}}
	fs.RecordInvocationDetails("timeline", "user-2-home_timeline", "1", ip, false, false)
	resolver := NewInvokeResolver(nil, nil, fs)
	ctx := ContextSkipGenericReserve(context.Background())
	if _, _, _, err := resolver.Resolve("timeline", "read", []DependencyInfo{{SenderVDAG: "user-2-home_timeline", SenderSeq: "1"}}, "user-2-home_timeline", "0", false, false, "", ctx); err != nil {
		t.Fatal(err)
	}
	if err := fs.ReleaseReplica("timeline", ip, "read", "user-2-home_timeline", "0"); err != nil {
		t.Fatal(err)
	}
	_, _, claimed, err := fs.GetIdleReplicaAtomic("timeline", "other-user")
	if err != nil || !claimed {
		t.Fatalf("backed social read pinned the pool claimed=%t err=%v", claimed, err)
	}
}

func TestDirtySocialReadStaysReservedThroughResolver(t *testing.T) {
	fs := newTimelineBudgetStore(t)
	ip := "10.0.0.9"
	fs.RecordInvocationDetails("timeline", "user-2-home_timeline", "1", ip, false, true)
	fs.NoteSoleHold(SoleHold{IP: ip, StateKey: "user-2-home_timeline", StateType: "home_timeline", Namespace: "user:2", Seq: 1, Keep: true})
	if err := fs.ReleaseReplica("timeline", ip, "write", "user-2-home_timeline", "1"); err != nil {
		// The write record did not move the replica to active. Put it idle explicitly.
	}
	fs.deployedFunctions["timeline"].activeReplicas = map[string]string{}
	fs.deployedFunctions["timeline"].idleReplicas = map[string]string{"timeline-a": ip}
	resolver := NewInvokeResolver(nil, nil, fs)
	ctx := ContextSkipGenericReserve(context.Background())
	if _, _, _, err := resolver.Resolve("timeline", "read", []DependencyInfo{{SenderVDAG: "user-2-home_timeline", SenderSeq: "1"}}, "user-2-home_timeline", "0", false, false, "", ctx); err != nil {
		t.Fatal(err)
	}
	if err := fs.ReleaseReplica("timeline", ip, "read", "user-2-home_timeline", "0"); err != nil {
		t.Fatal(err)
	}
	_, _, claimed, err := fs.GetIdleReplicaAtomic("timeline", "other-user")
	if err != nil {
		t.Fatal(err)
	}
	if claimed {
		t.Fatal("dirty inherited social state was offered to another namespace")
	}
}

func TestMaterializedTransitionReleasesTheDirectReservation(t *testing.T) {
	fs, err := InitFunctionStore(&memStorage{})
	if err != nil {
		t.Fatal(err)
	}
	ip := "10.0.0.9"
	fs.deployedFunctions["track"] = &Function{name: "track", replicas: 1, deployedReplicas: 1, activeReplicas: map[string]string{}, idleReplicas: map[string]string{"track-a": ip}, idleReplicasTs: map[string]time.Time{}}
	fs.RecordInvocationDetails("track", "camera-A", "1", ip, false, false)
	if _, running := fs.GetInvocationDetails("track", "camera-A", "1"); running {
		t.Fatal("consumer was already active")
	}
	fs.RecordInvocationDetails("track", "camera-A", "2", ip, true, false)
	if err := fs.ReleaseReplica("track", ip, "consumer", "camera-A", "2"); err != nil {
		t.Fatal(err)
	}
	_, _, claimed, err := fs.GetIdleReplicaAtomic("track", "other")
	if err != nil || !claimed {
		t.Fatalf("materialized successor stayed reserved claimed=%t err=%v", claimed, err)
	}
}

func TestFunctionDeleteDropsDirectReservations(t *testing.T) {
	fs, err := InitFunctionStore(&memStorage{})
	if err != nil {
		t.Fatal(err)
	}
	ip := "10.0.0.9"
	fs.deployedFunctions["track"] = &Function{name: "track", replicas: 1, deployedReplicas: 1, activeReplicas: map[string]string{}, idleReplicas: map[string]string{"track-a": ip}, idleReplicasTs: map[string]time.Time{}}
	fs.RecordInvocationDetails("track", "camera-A", "1", ip, false, false)
	fs.GetInvocationDetails("track", "camera-A", "1")
	fs.NoteSoleHold(SoleHold{IP: ip, StateKey: "camera-A", StateType: "track", Namespace: "camera-A", Seq: 2, Keep: true})
	if err := fs.RemoveDeployedFunction("track"); err != nil {
		t.Fatal(err)
	}
	if contains(fs.dependentContainers, ip) || fs.hasAnyHoldLocked(ip) {
		t.Fatal("function delete left a direct reservation")
	}
}

func TestBusinessPublicationRetiresTheObsoleteSameKey(t *testing.T) {
	fs := newTimelineBudgetStore(t)
	ip := "10.0.0.9"
	fs.NoteSoleHold(SoleHold{IP: ip, StateKey: "user-205-home_timeline", StateType: "home_timeline", Namespace: "user:205", Seq: 1, Keep: true})
	fs.NoteSoleHold(SoleHold{IP: ip, StateKey: "user-205-user_timeline", StateType: "user_timeline", Namespace: "user:205", Seq: 1, Keep: true})
	fs.ReleasePublishedKey(ip, "user-205-home_timeline", 2)
	if hold, ok := fs.soleHolds[ip]; !ok || hold.StateKey != "user-205-user_timeline" {
		t.Fatalf("other key was not preserved: %+v ok=%t extras=%+v", hold, ok, fs.extraHolds[ip])
	}
	if len(fs.extraHolds[ip]) != 0 {
		t.Fatalf("obsolete home hold remained %+v", fs.extraHolds[ip])
	}
}

func TestStalePublicationKeepsTheNewerHold(t *testing.T) {
	fs := newTimelineBudgetStore(t)
	ip := "10.0.0.9"
	fs.NoteSoleHold(SoleHold{IP: ip, StateKey: "user-205-home_timeline", StateType: "home_timeline", Namespace: "user:205", Seq: 3, Keep: true})
	fs.ReleasePublishedKey(ip, "user-205-home_timeline", 2)
	if hold := fs.soleHolds[ip]; hold.Seq != 3 {
		t.Fatalf("stale response cleared a newer hold %+v", hold)
	}
}

func TestExtraHoldUsesTheSameVersionRule(t *testing.T) {
	fs := newTimelineBudgetStore(t)
	ip := "10.0.0.9"
	fs.NoteSoleHold(SoleHold{IP: ip, StateKey: "user-1-home_timeline", StateType: "home_timeline", Namespace: "user:1", Seq: 4, Keep: true})
	fs.NoteSoleHold(SoleHold{IP: ip, StateKey: "user-205-home_timeline", StateType: "home_timeline", Namespace: "user:205", Seq: 1, Keep: true})
	fs.ReleasePublishedKey(ip, "user-205-home_timeline", 1)
	if len(fs.extraHolds[ip]) != 0 {
		t.Fatalf("published extra hold remained %+v", fs.extraHolds[ip])
	}
	fs.NoteSoleHold(SoleHold{IP: ip, StateKey: "user-205-home_timeline", StateType: "home_timeline", Namespace: "user:205", Seq: 5, Keep: true})
	fs.ReleasePublishedKey(ip, "user-205-home_timeline", 2)
	found := false
	for _, item := range fs.extraHolds[ip] {
		if item.StateKey == "user-205-home_timeline" && item.Seq == 5 {
			found = true
		}
	}
	if !found {
		t.Fatalf("stale response cleared the newer extra hold %+v", fs.extraHolds[ip])
	}
}

func TestReplacementGenerationIsNotClearedByAnOldResponse(t *testing.T) {
	fs := newTimelineBudgetStore(t)
	ip := "10.0.0.9"
	fs.NoteSoleHold(SoleHold{IP: ip, StateKey: "user-205-home_timeline", StateType: "home_timeline", Namespace: "user:205", Seq: 1, Keep: true})
	fs.ReplaceContainer(ip, "timeline-b")
	fs.ReleasePublishedKey(ip, "user-205-home_timeline", 2)
	if !fs.hasAnyHoldLocked(ip) {
		t.Fatal("a previous generation's response cleared the replacement")
	}
}

func TestStalePressureAckKeepsTheCurrentOwner(t *testing.T) {
	fs := newTimelineBudgetStore(t)
	ip := "10.0.0.9"
	fs.NoteSoleHold(SoleHold{IP: ip, StateKey: "user-205-home_timeline", StateType: "home_timeline", Namespace: "user:205", Seq: 2, Keep: true})
	lease, ok := fs.NextIdleSoleHold("timeline")
	if !ok || lease.Seq != 2 {
		t.Fatalf("lease %+v ok=%t", lease, ok)
	}
	if transition := fs.CompleteSolePublication(lease, "failed", 1); transition == "released" {
		t.Fatal("a stale pressure acknowledgement released the current owner")
	}
	if hold := fs.soleHolds[ip]; hold.Seq != 2 || hold.StateKey != "user-205-home_timeline" {
		t.Fatalf("current owner changed %+v", hold)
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
