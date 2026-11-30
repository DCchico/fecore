package handlers

import (
	"context"
	"testing"
	"time"
)

func handoffStore(t *testing.T) *FunctionStore {
	t.Helper()
	fs, err := InitFunctionStore(&memStorage{})
	if err != nil {
		t.Fatal(err)
	}
	fs.deployedFunctions["in-camera-mem-share"] = &Function{
		name:             "in-camera-mem-share",
		replicas:         2,
		deployedReplicas: 2,
		activeReplicas:   map[string]string{"producer-21": "10.62.4.112"},
		idleReplicas:     map[string]string{"camera-5": "10.62.4.113"},
		idleReplicasTs:   map[string]time.Time{},
	}
	fs.dependentContainers = []string{"10.62.4.113"}
	fs.RecordInvocationDetails("in-camera-mem-share", "vDAG5", "19", "10.62.4.113", false, true)
	return fs
}

func TestProducerClaimsBeforeLaterDependentBarges(t *testing.T) {
	fs := handoffStore(t)
	_, _, ok, err := fs.GetIdleReplicaAtomic("in-camera-mem-share", "req-22")
	if err != nil || ok {
		t.Fatalf("producer 22 should be waiting, ok=%t err=%v", ok, err)
	}
	if err := fs.ReleaseReplica("in-camera-mem-share", "10.62.4.112", "req-21", "vDAG11", "21"); err != nil {
		t.Fatal(err)
	}
	_, ip, ok, err := fs.GetIdleReplicaAtomic("in-camera-mem-share", "req-23")
	if err != nil || ok || ip != "" {
		t.Fatalf("consumer 23 barged into the replica producer 22 was waiting for ip=%s ok=%t err=%v", ip, ok, err)
	}
	_, ip, ok, err = fs.GetIdleReplicaAtomic("in-camera-mem-share", "req-22")
	if err != nil || !ok || ip != "10.62.4.112" {
		t.Fatalf("producer 22 claim ip=%s ok=%t err=%v", ip, ok, err)
	}
	owner, running := fs.claimPredecessor("in-camera-mem-share", "vDAG5", "19", true)
	if owner != "10.62.4.113" || running {
		t.Fatalf("camera 5 owner claim ip=%s running=%t", owner, running)
	}
	if err := fs.ReleaseReplica("in-camera-mem-share", "10.62.4.112", "req-22", "vDAG11", "22"); err != nil {
		t.Fatal(err)
	}
	_, ip, ok, err = fs.GetIdleReplicaAtomic("in-camera-mem-share", "req-23")
	if err != nil || !ok || ip != "10.62.4.112" {
		t.Fatalf("consumer 23 after producer 22 ip=%s ok=%t err=%v", ip, ok, err)
	}
}

func TestIndependentOwnerIsNotBehindTheGenericQueue(t *testing.T) {
	fs := handoffStore(t)
	if _, _, ok, err := fs.GetIdleReplicaAtomic("in-camera-mem-share", "req-22"); err != nil || ok {
		t.Fatal(err, ok)
	}
	resolver := NewInvokeResolver(nil, nil, fs)
	got, _, _, err := resolver.Resolve("in-camera-mem-share", "cam5-20", []DependencyInfo{{
		SenderVDAG: "vDAG5", SenderSeq: "19",
	}}, "vDAG5", "20", false, true, "", context.Background())
	if err != nil || got.Hostname() != "10.62.4.113" {
		t.Fatalf("camera 5 resolved %s err=%v", got.String(), err)
	}
	if len(fs.replicaWaiters["in-camera-mem-share"]) != 1 || fs.replicaWaiters["in-camera-mem-share"][0] != "req-22" {
		t.Fatalf("producer waiter changed: %+v", fs.replicaWaiters["in-camera-mem-share"])
	}
}

func TestExtraEligibleReplicaOverlapsAClaimedProducer(t *testing.T) {
	fs := handoffStore(t)
	if _, _, ok, err := fs.GetIdleReplicaAtomic("in-camera-mem-share", "req-22"); err != nil || ok {
		t.Fatal("the sole-held replica must not satisfy the generic producer", err, ok)
	}
	fs.deployedFunctions["in-camera-mem-share"].replicas = 3
	fs.deployedFunctions["in-camera-mem-share"].deployedReplicas = 3
	fs.deployedFunctions["in-camera-mem-share"].idleReplicas["generic-b"] = "10.62.4.114"
	if err := fs.ReleaseReplica("in-camera-mem-share", "10.62.4.112", "req-21", "vDAG11", "21"); err != nil {
		t.Fatal(err)
	}
	_, ip, ok, err := fs.GetIdleReplicaAtomic("in-camera-mem-share", "other-ns")
	if err != nil || !ok || ip == "10.62.4.113" {
		t.Fatalf("independent namespace ip=%s ok=%t err=%v", ip, ok, err)
	}
	_, ip22, ok, err := fs.GetIdleReplicaAtomic("in-camera-mem-share", "req-22")
	if err != nil || !ok || ip22 == "" || ip22 == ip || ip22 == "10.62.4.113" {
		t.Fatalf("producer 22 ip=%s other=%s ok=%t err=%v", ip22, ip, ok, err)
	}
}

func TestCancelBeforeGrantDoesNotKeepTheLease(t *testing.T) {
	fs := handoffStore(t)
	if _, _, ok, err := fs.GetIdleReplicaAtomic("in-camera-mem-share", "req-22"); err != nil || ok {
		t.Fatal(err, ok)
	}
	fs.AbandonReplicaWait("in-camera-mem-share", "req-22")
	fs.AbandonReplicaWait("in-camera-mem-share", "req-22")
	if err := fs.ReleaseReplica("in-camera-mem-share", "10.62.4.112", "req-21", "vDAG11", "21"); err != nil {
		t.Fatal(err)
	}
	_, ip, ok, err := fs.GetIdleReplicaAtomic("in-camera-mem-share", "req-23")
	if err != nil || !ok || ip != "10.62.4.112" {
		t.Fatalf("canceled producer still blocked the replica ip=%s ok=%t err=%v", ip, ok, err)
	}
}

func TestStaleWaiterCannotPassANewerWaiter(t *testing.T) {
	fs := handoffStore(t)
	if _, _, ok, err := fs.GetIdleReplicaAtomic("in-camera-mem-share", "old"); err != nil || ok {
		t.Fatal(err, ok)
	}
	if _, _, ok, err := fs.GetIdleReplicaAtomic("in-camera-mem-share", "newer"); err != nil || ok {
		t.Fatal(err, ok)
	}
	fs.AbandonReplicaWait("in-camera-mem-share", "old")
	if err := fs.ReleaseReplica("in-camera-mem-share", "10.62.4.112", "req-21", "vDAG11", "21"); err != nil {
		t.Fatal(err)
	}
	_, ip, ok, err := fs.GetIdleReplicaAtomic("in-camera-mem-share", "old")
	if err != nil || ok {
		t.Fatalf("stale waiter reclaimed the head ip=%s ok=%t err=%v", ip, ok, err)
	}
	_, ip, ok, err = fs.GetIdleReplicaAtomic("in-camera-mem-share", "newer")
	if err != nil || !ok || ip != "10.62.4.112" {
		t.Fatalf("newer waiter ip=%s ok=%t err=%v", ip, ok, err)
	}
}

func TestFunctionReplacementDropsTheOldWaiter(t *testing.T) {
	fs := handoffStore(t)
	if _, _, ok, err := fs.GetIdleReplicaAtomic("in-camera-mem-share", "req-22"); err != nil || ok {
		t.Fatal(err, ok)
	}
	if err := fs.RemoveDeployedFunction("in-camera-mem-share"); err != nil {
		t.Fatal(err)
	}
	fs.deployedFunctions["in-camera-mem-share"] = &Function{
		name:             "in-camera-mem-share",
		replicas:         1,
		deployedReplicas: 1,
		activeReplicas:   map[string]string{},
		idleReplicas:     map[string]string{"fresh": "10.62.4.200"},
		idleReplicasTs:   map[string]time.Time{},
	}
	_, ip, ok, err := fs.GetIdleReplicaAtomic("in-camera-mem-share", "replacement")
	if err != nil || !ok || ip != "10.62.4.200" {
		t.Fatalf("replacement generation ip=%s ok=%t err=%v waiters=%v", ip, ok, err, fs.replicaWaiters["in-camera-mem-share"])
	}
}
