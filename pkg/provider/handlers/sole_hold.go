package handlers

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"strconv"
	"time"
)

// SoleHold is the state identity of an unpublished direct object. The
// container IP is the only replica that can publish it. A free scheduler
// slot is not permission to overwrite that replica.
type SoleHold struct {
	IP         string
	StateKey   string
	StateType  string
	Namespace  string
	Seq        int
	Keep       bool
	Container  string
	Lease      string
	Generation uint64
	Epoch      uint64
	Done       bool
	Unknown    bool
}

type soleHoldContextKey struct{}

type skipGenericReserveKey struct{}

// ContextSkipGenericReserve marks a Social read. It must not create a new
// direct-container reservation. Other applications keep the generic reserve.
func ContextSkipGenericReserve(ctx context.Context) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, skipGenericReserveKey{}, true)
}

func skipGenericReserve(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	skip, _ := ctx.Value(skipGenericReserveKey{}).(bool)
	return skip
}

// ContextWithSoleHold attaches the direct object named by this request.
func ContextWithSoleHold(ctx context.Context, hold SoleHold) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, soleHoldContextKey{}, hold)
}

// SoleHoldFromContext returns the direct object for this request.
func SoleHoldFromContext(ctx context.Context) (SoleHold, bool) {
	if ctx == nil {
		return SoleHold{}, false
	}
	hold, ok := ctx.Value(soleHoldContextKey{}).(SoleHold)
	return hold, ok && hold.Keep && hold.StateKey != ""
}

// SoleHoldFromRequest records a direct timeline object. Other applications
// do not send state_key, and a non-direct placement does not create a hold.
func SoleHoldFromRequest(body []byte, stateLocation string) (SoleHold, bool) {
	if stateLocation != "direct" || len(body) == 0 {
		return SoleHold{}, false
	}
	var doc struct {
		Op        string `json:"op"`
		StateKey  string `json:"state_key"`
		StateType string `json:"state_type"`
		Namespace string `json:"namespace"`
		Seq       int    `json:"seq"`
	}
	if err := json.Unmarshal(body, &doc); err != nil || doc.StateKey == "" || doc.StateType == "" {
		return SoleHold{}, false
	}
	// A read does not create a sole copy. A read of an already published
	// version must not pin a replica, and a read of a dirty version keeps
	// the hold the write already recorded.
	if doc.Op == "read_user" || doc.Op == "read_home" {
		return SoleHold{}, false
	}
	return SoleHold{
		StateKey:  doc.StateKey,
		StateType: doc.StateType,
		Namespace: doc.Namespace,
		Seq:       doc.Seq,
		Keep:      true,
	}, true
}

// PublicationOutcome is the owner's attested result for one pressure read.
// unknown means the process may still be running. failed means it stopped
// without publishing this version. backed means this exact version is already
// in shared memory. published means this call wrote that version.
type PublicationOutcome struct {
	Status  string
	Version int
	Bytes   int
}

func (fs *FunctionStore) ensureSoleMaps() {
	if fs.soleHolds == nil {
		fs.soleHolds = map[string]SoleHold{}
	}
	if fs.extraHolds == nil {
		fs.extraHolds = map[string][]SoleHold{}
	}
	if fs.soleLease == nil {
		fs.soleLease = map[string]SoleHold{}
	}
	if fs.generation == nil {
		fs.generation = map[string]uint64{}
	}
}

// ReadOnlyTimeline reports a timeline read. Reads do not reserve a replica.
// PublishedKey is the timeline identity this business call wrote.
func PublishedKey(requestBody, responseBody []byte) (string, int, bool) {
	var req struct {
		StateKey string `json:"state_key"`
	}
	var resp struct {
		Version int `json:"version"`
	}
	if json.Unmarshal(requestBody, &req) != nil || req.StateKey == "" {
		return "", 0, false
	}
	_ = json.Unmarshal(responseBody, &resp)
	return req.StateKey, resp.Version, true
}

func ReadOnlyTimeline(body []byte) bool {
	var doc struct {
		Op string `json:"op"`
	}
	if json.Unmarshal(body, &doc) != nil {
		return false
	}
	return doc.Op == "read_user" || doc.Op == "read_home"
}

// NoteSoleHold remembers one unpublished key. A second key on the same
// container is kept separately. An in-flight publication lease is not replaced.
func (fs *FunctionStore) NoteSoleHold(hold SoleHold) {
	if fs == nil || hold.IP == "" || hold.StateKey == "" {
		return
	}
	fs.dfMu.Lock()
	defer fs.dfMu.Unlock()
	fs.ensureSoleMaps()
	fs.ensurePublicationLocked()
	if lease, busy := fs.soleLease[hold.IP]; busy && !lease.Done && lease.StateKey == hold.StateKey {
		return
	}
	if fs.generation[hold.IP] == 0 {
		fs.generation[hold.IP] = 1
	}
	if hold.Generation == 0 {
		hold.Generation = fs.generation[hold.IP]
	}
	if hold.Epoch == 0 {
		hold.Epoch = fs.publicationEpoch
	}
	// A publication that already committed this version, or a newer hold,
	// must not be replaced by a late or stale registration.
	if fs.obsoleteHoldLocked(hold) || fs.keepNewerHoldLocked(hold) {
		return
	}
	if current, ok := fs.soleHolds[hold.IP]; ok && current.StateKey != "" && current.StateKey != hold.StateKey {
		fs.extraHolds[hold.IP] = appendUniqueHold(fs.extraHolds[hold.IP], hold)
	} else {
		fs.soleHolds[hold.IP] = hold
	}
	if !contains(fs.dependentContainers, hold.IP) {
		fs.dependentContainers = append(fs.dependentContainers, hold.IP)
	}
	fs.holdSince[hold.IP+"\x00"+hold.StateKey] = time.Now()
}

func appendUniqueHold(list []SoleHold, hold SoleHold) []SoleHold {
	for i, item := range list {
		if item.StateKey == hold.StateKey {
			list[i] = hold
			return list
		}
	}
	return append(list, hold)
}

func (fs *FunctionStore) hasAnyHoldLocked(ip string) bool {
	if hold, ok := fs.soleHolds[ip]; ok && hold.StateKey != "" {
		return true
	}
	return len(fs.extraHolds[ip]) > 0
}

// NextIdleSoleHold claims the owning container the same way a business call
// does: it leaves the idle set and enters the active set under one lock.
// GetInvocationDetails therefore reports the owner as running until the
// publication lease completes.
func (fs *FunctionStore) NextIdleSoleHold(fn string) (SoleHold, bool) {
	fs.dfMu.Lock()
	defer fs.dfMu.Unlock()
	function := fs.deployedFunctions[fn]
	if function == nil {
		return SoleHold{}, false
	}
	fs.ensureSoleMaps()
	for name, ip := range function.idleReplicas {
		hold, ok := fs.soleHolds[ip]
		if !ok || hold.StateKey == "" || !contains(fs.dependentContainers, ip) {
			continue
		}
		if lease, busy := fs.soleLease[ip]; busy && !lease.Done {
			continue
		}
		delete(function.idleReplicas, name)
		if function.idleReplicasTs != nil {
			delete(function.idleReplicasTs, name)
		}
		if function.activeReplicas == nil {
			function.activeReplicas = map[string]string{}
		}
		function.activeReplicas[name] = ip
		if fs.generation[ip] == 0 {
			fs.generation[ip] = 1
		}
		fs.nextLease++
		hold.IP = ip
		hold.Container = name
		hold.Lease = fmt.Sprintf("pub-%d", fs.nextLease)
		hold.Generation = fs.generation[ip]
		hold.Done = false
		fs.soleLease[ip] = hold
		fs.soleHolds[ip] = hold
		return hold, true
	}
	return SoleHold{}, false
}

// ReplaceContainer records that this IP now belongs to a new container.
// Leases captured under the previous generation cannot release its state.
func (fs *FunctionStore) ReplaceContainer(ip, newName string) {
	fs.dfMu.Lock()
	defer fs.dfMu.Unlock()
	fs.ensureSoleMaps()
	fs.generation[ip]++
	if fs.generation[ip] == 0 {
		fs.generation[ip] = 1
	}
	for _, function := range fs.deployedFunctions {
		if function == nil {
			continue
		}
		for name, candidate := range function.idleReplicas {
			if candidate == ip {
				delete(function.idleReplicas, name)
				function.idleReplicas[newName] = ip
			}
		}
		for name, candidate := range function.activeReplicas {
			if candidate == ip {
				delete(function.activeReplicas, name)
				function.activeReplicas[newName] = ip
			}
		}
	}
}

// CompleteSolePublication applies one lease. A mismatched lease, version,
// key, or container generation does not change a newer hold.
func (fs *FunctionStore) CompleteSolePublication(lease SoleHold, status string, version int) string {
	fs.dfMu.Lock()
	defer fs.dfMu.Unlock()
	fs.ensureSoleMaps()
	current, ok := fs.soleLease[lease.IP]
	if !ok || current.Done || current.Lease != lease.Lease || current.StateKey != lease.StateKey || current.Seq != lease.Seq || current.Generation != lease.Generation || fs.generation[lease.IP] != lease.Generation {
		log.Printf("[sole-hold] id=%s state_key=%s version=%d generation=%d lease=%s status=stale reservation=kept", lease.Lease, lease.StateKey, lease.Seq, lease.Generation, lease.Lease)
		return "stale"
	}
	transition := "kept"
	switch status {
	case "unknown":
		fs.quarantineLocked(current)
		current.Done = true
		current.Unknown = true
		fs.soleLease[lease.IP] = current
		transition = "quarantined"
	case "published", "backed":
		if version == lease.Seq && lease.Seq > 0 {
			fs.dropKeyLocked(lease.IP, lease.StateKey)
			transition = "released"
		}
		fs.returnIdleLocked(current)
		delete(fs.soleLease, lease.IP)
	default:
		fs.returnIdleLocked(current)
		delete(fs.soleLease, lease.IP)
	}
	log.Printf("[sole-hold] id=%s state_key=%s version=%d generation=%d lease=%s status=%s attested=%d reservation=%s", lease.Lease, lease.StateKey, lease.Seq, lease.Generation, lease.Lease, status, version, transition)
	return transition
}

func (fs *FunctionStore) dropKeyLocked(ip, stateKey string) {
	fs.noteHoldReleasedLocked(ip, stateKey)
	if hold, ok := fs.soleHolds[ip]; ok && hold.StateKey == stateKey {
		delete(fs.soleHolds, ip)
		if next := fs.extraHolds[ip]; len(next) > 0 {
			fs.soleHolds[ip] = next[0]
			fs.extraHolds[ip] = next[1:]
		}
	} else if list := fs.extraHolds[ip]; len(list) > 0 {
		kept := list[:0]
		for _, item := range list {
			if item.StateKey != stateKey {
				kept = append(kept, item)
			}
		}
		fs.extraHolds[ip] = kept
	}
	if !fs.hasAnyHoldLocked(ip) && contains(fs.dependentContainers, ip) {
		fs.dependentContainers = remove(fs.dependentContainers, ip)
	}
}

func (fs *FunctionStore) returnIdleLocked(lease SoleHold) {
	for _, function := range fs.deployedFunctions {
		if function == nil || function.activeReplicas == nil {
			continue
		}
		name := ""
		for candidate, ip := range function.activeReplicas {
			if ip == lease.IP && (lease.Container == "" || candidate == lease.Container) {
				name = candidate
				break
			}
		}
		if name == "" {
			continue
		}
		delete(function.activeReplicas, name)
		if function.idleReplicas == nil {
			function.idleReplicas = map[string]string{}
		}
		function.idleReplicas[name] = lease.IP
		return
	}
}

func (fs *FunctionStore) quarantineLocked(lease SoleHold) {
	for _, function := range fs.deployedFunctions {
		if function == nil || function.activeReplicas == nil {
			continue
		}
		for name, ip := range function.activeReplicas {
			if ip == lease.IP {
				delete(function.activeReplicas, name)
				return
			}
		}
	}
}

// ReleasePublishedKey retires the obsolete hold for this key after the
// completed call proved that version is in shared memory. Primary and extra
// holds use the same rule. A newer hold, another key, and a replacement
// generation stay reserved. An older response cannot clear them.
func (fs *FunctionStore) ReleasePublishedKey(ip, stateKey string, version int) {
	fs.dfMu.Lock()
	defer fs.dfMu.Unlock()
	fs.ensureSoleMaps()
	if stateKey == "" || version <= 0 {
		return
	}
	currentGen := fs.generation[ip]
	if lease, ok := fs.soleLease[ip]; ok && !lease.Done {
		if lease.StateKey != stateKey || version < lease.Seq || (currentGen != 0 && lease.Generation != currentGen) {
			return
		}
	}
	if !fs.retireObsoleteLocked(ip, stateKey, version) {
		return
	}
	if lease, ok := fs.soleLease[ip]; ok && !lease.Done && lease.StateKey == stateKey && version >= lease.Seq && lease.Generation == currentGen {
		fs.returnIdleLocked(lease)
		delete(fs.soleLease, ip)
	}
}

func (fs *FunctionStore) retireObsoleteLocked(ip, stateKey string, version int) bool {
	currentGen := fs.generation[ip]
	obsolete := func(hold SoleHold) bool {
		if hold.StateKey != stateKey || version < hold.Seq {
			return false
		}
		if hold.Generation != 0 && currentGen != 0 && hold.Generation != currentGen {
			return false
		}
		return true
	}
	if hold, ok := fs.soleHolds[ip]; ok && hold.StateKey == stateKey {
		if !obsolete(hold) {
			return false
		}
		delete(fs.soleHolds, ip)
		if next := fs.extraHolds[ip]; len(next) > 0 {
			fs.soleHolds[ip] = next[0]
			fs.extraHolds[ip] = next[1:]
		}
		if !fs.hasAnyHoldLocked(ip) && contains(fs.dependentContainers, ip) {
			fs.dependentContainers = remove(fs.dependentContainers, ip)
		}
		return true
	}
	list := append([]SoleHold(nil), fs.extraHolds[ip]...)
	kept := make([]SoleHold, 0, len(list))
	retired := false
	for _, item := range list {
		if item.StateKey == stateKey && obsolete(item) {
			retired = true
			continue
		}
		kept = append(kept, item)
	}
	if !retired {
		return false
	}
	fs.extraHolds[ip] = kept
	if !fs.hasAnyHoldLocked(ip) && contains(fs.dependentContainers, ip) {
		fs.dependentContainers = remove(fs.dependentContainers, ip)
	}
	return true
}

func materializeReadOp(stateType string) string {
	if stateType == "user_timeline" {
		return "read_user"
	}
	if stateType == "home_timeline" {
		return "read_home"
	}
	return ""
}

func materializeSucceeded(body []byte) bool {
	var doc struct {
		OK           bool   `json:"ok"`
		Access       string `json:"access"`
		PublishBytes int    `json:"publish_bytes"`
	}
	if json.Unmarshal(body, &doc) != nil || !doc.OK {
		return false
	}
	return doc.Access == "shared_memory" || doc.Access == "remote" || doc.PublishBytes > 0
}

func classifyPublication(body []byte, hold SoleHold) PublicationOutcome {
	var doc struct {
		OK           bool   `json:"ok"`
		Access       string `json:"access"`
		PublishBytes int    `json:"publish_bytes"`
		Version      int    `json:"version"`
	}
	if json.Unmarshal(body, &doc) != nil || !doc.OK || hold.Seq <= 0 || doc.Version != hold.Seq {
		return PublicationOutcome{Status: "failed", Version: doc.Version, Bytes: doc.PublishBytes}
	}
	if (doc.Access == "shared_memory" || doc.Access == "remote") && doc.PublishBytes > 0 {
		return PublicationOutcome{Status: "published", Version: doc.Version, Bytes: doc.PublishBytes}
	}
	if doc.Access == "direct" && doc.PublishBytes == 0 {
		return PublicationOutcome{Status: "backed", Version: doc.Version, Bytes: 0}
	}
	return PublicationOutcome{Status: "failed", Version: doc.Version, Bytes: doc.PublishBytes}
}

// MaterializeSoleCopy asks the owning container to publish its unpublished
// timeline. The call does not take a second replica slot. A direct response
// with no publication leaves the reservation in place.
func MaterializeSoleCopy(ctx context.Context, hold SoleHold) PublicationOutcome {
	op := materializeReadOp(hold.StateType)
	if op == "" || hold.IP == "" || hold.StateKey == "" {
		return PublicationOutcome{Status: "failed"}
	}
	payload, err := json.Marshal(map[string]interface{}{
		"op":             op,
		"namespace":      hold.Namespace,
		"state_type":     hold.StateType,
		"state_key":      hold.StateKey,
		"seq":            hold.Seq,
		"state_location": "shared_memory",
		"dependent":      "direct",
		"limit":          10,
	})
	if err != nil {
		return PublicationOutcome{Status: "failed"}
	}
	host := hold.IP
	if _, _, err := net.SplitHostPort(host); err != nil {
		host = net.JoinHostPort(hold.IP, "8080")
	}
	callCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(callCtx, http.MethodPost, "http://"+host+"/", bytes.NewReader(payload))
	if err != nil {
		return PublicationOutcome{Status: "unknown"}
	}
	req.Header.Set("Content-Type", "application/json")
	// The timeline image copies these headers over the JSON fields.
	req.Header.Set("state-location", "shared_memory")
	req.Header.Set("dependent-state-location", "direct")
	if hold.Epoch > 0 {
		req.Header.Set("X-Publication-Epoch", strconv.FormatUint(hold.Epoch, 10))
	}
	if hold.Generation > 0 {
		req.Header.Set("X-Publication-Generation", strconv.FormatUint(hold.Generation, 10))
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return PublicationOutcome{Status: "unknown"}
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return PublicationOutcome{Status: "unknown"}
	}
	if resp.StatusCode != http.StatusOK {
		return PublicationOutcome{Status: "failed"}
	}
	return classifyPublication(body, hold)
}
