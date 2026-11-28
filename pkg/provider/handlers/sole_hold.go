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
	"time"
)

// SoleHold is the state identity of an unpublished direct object. The
// container IP is the only replica that can publish it. A free scheduler
// slot is not permission to overwrite that replica.
type SoleHold struct {
	IP        string
	StateKey  string
	StateType string
	Namespace string
	Seq       int
	Keep      bool
}

type soleHoldContextKey struct{}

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
		StateKey  string `json:"state_key"`
		StateType string `json:"state_type"`
		Namespace string `json:"namespace"`
		Seq       int    `json:"seq"`
	}
	if err := json.Unmarshal(body, &doc); err != nil || doc.StateKey == "" || doc.StateType == "" {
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

func (fs *FunctionStore) ensureSoleMaps() {
	if fs.soleHolds == nil {
		fs.soleHolds = map[string]SoleHold{}
	}
	if fs.soleBusy == nil {
		fs.soleBusy = map[string]bool{}
	}
}

// NoteSoleHold remembers the unpublished object on this container.
func (fs *FunctionStore) NoteSoleHold(hold SoleHold) {
	if fs == nil || hold.IP == "" || hold.StateKey == "" {
		return
	}
	fs.dfMu.Lock()
	defer fs.dfMu.Unlock()
	fs.ensureSoleMaps()
	fs.soleHolds[hold.IP] = hold
}

func (fs *FunctionStore) clearSoleHoldLocked(ip string) {
	if fs.soleHolds != nil {
		delete(fs.soleHolds, ip)
	}
	if fs.soleBusy != nil {
		delete(fs.soleBusy, ip)
	}
}

// NextIdleSoleHold selects one idle reserved container that can publish its
// own object. The container stays reserved until that publication succeeds.
func (fs *FunctionStore) NextIdleSoleHold(fn string) (SoleHold, bool) {
	fs.dfMu.Lock()
	defer fs.dfMu.Unlock()
	function := fs.deployedFunctions[fn]
	if function == nil {
		return SoleHold{}, false
	}
	fs.ensureSoleMaps()
	for _, ip := range function.idleReplicas {
		hold, ok := fs.soleHolds[ip]
		if !ok || hold.StateKey == "" || fs.soleBusy[ip] || !contains(fs.dependentContainers, ip) {
			continue
		}
		fs.soleBusy[ip] = true
		hold.IP = ip
		return hold, true
	}
	return SoleHold{}, false
}

// FinishSoleAttempt ends one publication attempt. The reservation remains
// unless the owner published the object.
func (fs *FunctionStore) FinishSoleAttempt(ip string, published bool) {
	fs.dfMu.Lock()
	defer fs.dfMu.Unlock()
	fs.ensureSoleMaps()
	delete(fs.soleBusy, ip)
	if !published {
		return
	}
	if contains(fs.dependentContainers, ip) {
		fs.dependentContainers = remove(fs.dependentContainers, ip)
	}
	delete(fs.soleHolds, ip)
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

// MaterializeSoleCopy asks the owning container to publish its unpublished
// timeline. The call does not take a second replica slot. A direct response
// with no publication leaves the reservation in place.
func MaterializeSoleCopy(ctx context.Context, hold SoleHold) bool {
	op := materializeReadOp(hold.StateType)
	if op == "" || hold.IP == "" || hold.StateKey == "" {
		return false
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
		return false
	}
	host := hold.IP
	if _, _, err := net.SplitHostPort(host); err != nil {
		host = net.JoinHostPort(hold.IP, "8080")
	}
	callCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(callCtx, http.MethodPost, "http://"+host+"/", bytes.NewReader(payload))
	if err != nil {
		return false
	}
	req.Header.Set("Content-Type", "application/json")
	// The timeline image copies these headers over the JSON fields.
	req.Header.Set("state-location", "shared_memory")
	req.Header.Set("dependent-state-location", "direct")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		log.Printf("[sole-hold] materialize %s ip=%s err=%v", hold.StateKey, hold.IP, err)
		return false
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil || resp.StatusCode != http.StatusOK {
		log.Printf("[sole-hold] materialize %s ip=%s status=%d err=%v", hold.StateKey, hold.IP, resp.StatusCode, err)
		return false
	}
	ok := materializeSucceeded(body)
	log.Printf("[sole-hold] materialize %s ip=%s published=%t", hold.StateKey, hold.IP, ok)
	return ok
}

// MaterializeSummary is the log line for one pressure publication.
func MaterializeSummary(hold SoleHold, published bool) string {
	return fmt.Sprintf("state_key=%s ip=%s published=%t", hold.StateKey, hold.IP, published)
}
