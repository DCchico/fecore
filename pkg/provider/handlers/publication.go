package handlers

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

// PublicationTicket is the identity established before a Social container
// enqueues a background publication. An acknowledgement must match it.
type PublicationTicket struct {
	ID         string
	IP         string
	Container  string
	Key        string
	Version    int
	Generation uint64
	Epoch      uint64
}

type publicationRecord struct {
	PublicationTicket
	Retired bool
}

type publicationBox struct {
	Ticket PublicationTicket
	OK     bool
}

type publicationBoxKey struct{}

// PublicationAck is one successful shared-memory commit. It is not a business claim.
type PublicationAck struct {
	Ticket     string `json:"ticket"`
	Key        string `json:"state_key"`
	Version    int    `json:"version"`
	Epoch      uint64 `json:"epoch"`
	Generation uint64 `json:"generation"`
	IP         string `json:"container_ip"`
	Container  string `json:"container"`
}

var (
	resolverSleepN   atomic.Int64
	resolverSleepNS  atomic.Int64
	materializeN     atomic.Int64
	materializeNS    atomic.Int64
	occupancyClaim   atomic.Int64
	occupancyRelease atomic.Int64
	pubRetired       atomic.Int64
	pubEarly         atomic.Int64
	pubIdempotent    atomic.Int64
	pubRejected      atomic.Int64
	pubStale         atomic.Int64
	holdDurationNS   atomic.Int64
	holdDurationN    atomic.Int64
)

func nextPublicationEpoch() uint64 {
	const path = "/dev/shm/fecore-publication-epoch"
	current := uint64(0)
	if raw, err := os.ReadFile(path); err == nil {
		fmt.Sscanf(strings.TrimSpace(string(raw)), "%d", &current)
	}
	next := current + 1
	if next == 0 {
		next = 1
	}
	_ = os.WriteFile(path, []byte(strconv.FormatUint(next, 10)), 0644)
	return next
}

func WithPublicationBox(ctx context.Context) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, publicationBoxKey{}, &publicationBox{})
}

func PublicationTicketFromContext(ctx context.Context) (PublicationTicket, bool) {
	if ctx == nil {
		return PublicationTicket{}, false
	}
	box, _ := ctx.Value(publicationBoxKey{}).(*publicationBox)
	if box == nil || !box.OK {
		return PublicationTicket{}, false
	}
	return box.Ticket, true
}

func noteResolverSleep(d time.Duration) {
	resolverSleepN.Add(1)
	resolverSleepNS.Add(int64(d))
}

func noteMaterialize(d time.Duration) {
	materializeN.Add(1)
	materializeNS.Add(int64(d))
}

func noteOccupancy(kind string) {
	switch kind {
	case "claim":
		occupancyClaim.Add(1)
	case "release":
		occupancyRelease.Add(1)
	}
}

func (fs *FunctionStore) ensurePublicationLocked() {
	if fs.tickets == nil {
		fs.tickets = map[string]*publicationRecord{}
	}
	if fs.backedVersion == nil {
		fs.backedVersion = map[string]int{}
	}
	if fs.holdSince == nil {
		fs.holdSince = map[string]time.Time{}
	}
}

func (fs *FunctionStore) PublicationAckURL() string {
	if fs == nil || fs.fecoreIP == "" || fs.fecorePort == 0 {
		return ""
	}
	return fmt.Sprintf("http://%s:%d/system/social-publication", fs.fecoreIP, fs.fecorePort)
}

func (fs *FunctionStore) RegisterPublicationTicket(hold SoleHold) (PublicationTicket, bool) {
	if fs == nil || hold.IP == "" || hold.StateKey == "" || !hold.Keep {
		return PublicationTicket{}, false
	}
	fs.dfMu.Lock()
	defer fs.dfMu.Unlock()
	fs.ensureSoleMaps()
	fs.ensurePublicationLocked()
	if fs.generation[hold.IP] == 0 {
		fs.generation[hold.IP] = 1
	}
	if hold.Generation == 0 {
		hold.Generation = fs.generation[hold.IP]
	}
	if hold.Epoch == 0 {
		hold.Epoch = fs.publicationEpoch
	}
	fs.pubSeq++
	ticket := PublicationTicket{
		ID:         fmt.Sprintf("pub-%d-%d", hold.Epoch, fs.pubSeq),
		IP:         hold.IP,
		Container:  hold.Container,
		Key:        hold.StateKey,
		Version:    hold.Seq,
		Generation: hold.Generation,
		Epoch:      hold.Epoch,
	}
	fs.tickets[ticket.ID] = &publicationRecord{PublicationTicket: ticket}
	return ticket, true
}

func backedIdentity(ip, key string, epoch, generation uint64) string {
	return fmt.Sprintf("%s\x00%s\x00%d\x00%d", ip, key, epoch, generation)
}

func (fs *FunctionStore) obsoleteHoldLocked(hold SoleHold) bool {
	mark, ok := fs.backedVersion[backedIdentity(hold.IP, hold.StateKey, hold.Epoch, hold.Generation)]
	return ok && hold.Seq > 0 && mark >= hold.Seq
}

func (fs *FunctionStore) keepNewerHoldLocked(hold SoleHold) bool {
	if current, ok := fs.soleHolds[hold.IP]; ok && newerReservation(current, hold) {
		return true
	}
	for _, extra := range fs.extraHolds[hold.IP] {
		if newerReservation(extra, hold) {
			return true
		}
	}
	return false
}

func newerReservation(existing, incoming SoleHold) bool {
	if existing.StateKey != incoming.StateKey {
		return false
	}
	if incoming.Epoch != existing.Epoch {
		return incoming.Epoch < existing.Epoch
	}
	if incoming.Generation != existing.Generation {
		return incoming.Generation < existing.Generation
	}
	return existing.Seq > incoming.Seq
}

func (fs *FunctionStore) noteHoldReleasedLocked(ip, stateKey string) {
	if fs.holdSince == nil {
		return
	}
	key := ip + "\x00" + stateKey
	started, ok := fs.holdSince[key]
	if !ok {
		return
	}
	delete(fs.holdSince, key)
	holdDurationN.Add(1)
	holdDurationNS.Add(int64(time.Since(started)))
}

func (fs *FunctionStore) rememberBackedLocked(ticket PublicationTicket) {
	key := backedIdentity(ticket.IP, ticket.Key, ticket.Epoch, ticket.Generation)
	if current, ok := fs.backedVersion[key]; !ok || ticket.Version > current {
		fs.backedVersion[key] = ticket.Version
	}
}

func holdMatchesTicket(hold SoleHold, ticket PublicationTicket) bool {
	if hold.StateKey != ticket.Key {
		return false
	}
	if hold.Epoch != 0 && ticket.Epoch != 0 && hold.Epoch != ticket.Epoch {
		return false
	}
	if hold.Generation != 0 && ticket.Generation != 0 && hold.Generation != ticket.Generation {
		return false
	}
	return true
}

func (fs *FunctionStore) hasNewerHoldLocked(ticket PublicationTicket) bool {
	check := func(hold SoleHold) bool {
		return holdMatchesTicket(hold, ticket) && hold.Seq > ticket.Version
	}
	if hold, ok := fs.soleHolds[ticket.IP]; ok && check(hold) {
		return true
	}
	for _, extra := range fs.extraHolds[ticket.IP] {
		if check(extra) {
			return true
		}
	}
	return false
}

func (fs *FunctionStore) retireMatchingHoldLocked(ticket PublicationTicket) bool {
	if hold, ok := fs.soleHolds[ticket.IP]; ok && holdMatchesTicket(hold, ticket) && hold.Seq <= ticket.Version {
		fs.dropKeyLocked(ticket.IP, ticket.Key)
		return true
	}
	for _, extra := range fs.extraHolds[ticket.IP] {
		if holdMatchesTicket(extra, ticket) && extra.Seq <= ticket.Version {
			fs.dropKeyLocked(ticket.IP, ticket.Key)
			return true
		}
	}
	return false
}

// AcknowledgePublication retires only a matching sole-copy hold. It does not
// release an active business replica. A repeated acknowledgement is idempotent.
func (fs *FunctionStore) AcknowledgePublication(ack PublicationAck) string {
	if fs == nil {
		pubRejected.Add(1)
		return "rejected"
	}
	fs.dfMu.Lock()
	defer fs.dfMu.Unlock()
	fs.ensurePublicationLocked()
	record := fs.tickets[ack.Ticket]
	if record == nil || ack.Ticket == "" || ack.Key != record.Key || ack.Version != record.Version || ack.IP != record.IP || ack.Epoch != record.Epoch || ack.Generation != record.Generation {
		pubRejected.Add(1)
		return "rejected"
	}
	if ack.Container != "" && record.Container != "" && ack.Container != record.Container {
		pubRejected.Add(1)
		return "rejected"
	}
	if gen := fs.generation[ack.IP]; gen != 0 && gen != ack.Generation {
		pubRejected.Add(1)
		return "rejected"
	}
	if record.Retired {
		pubIdempotent.Add(1)
		return "idempotent"
	}
	fs.rememberBackedLocked(record.PublicationTicket)
	record.Retired = true
	if fs.hasNewerHoldLocked(record.PublicationTicket) {
		pubStale.Add(1)
		return "stale"
	}
	if fs.retireMatchingHoldLocked(record.PublicationTicket) {
		pubRetired.Add(1)
		return "retired"
	}
	pubEarly.Add(1)
	return "early"
}

func PublicationStats() map[string]int64 {
	return map[string]int64{
		"resolver_sleeps":   resolverSleepN.Load(),
		"resolver_sleep_ns": resolverSleepNS.Load(),
		"materialize_n":     materializeN.Load(),
		"materialize_ns":    materializeNS.Load(),
		"occupancy_claim":   occupancyClaim.Load(),
		"occupancy_release": occupancyRelease.Load(),
		"ack_retired":       pubRetired.Load(),
		"ack_early":         pubEarly.Load(),
		"ack_idempotent":    pubIdempotent.Load(),
		"ack_rejected":      pubRejected.Load(),
		"ack_stale":         pubStale.Load(),
		"hold_duration_n":   holdDurationN.Load(),
		"hold_duration_ns":  holdDurationNS.Load(),
	}
}

func MakeSocialPublicationHandler(fs *FunctionStore) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodGet {
			_ = json.NewEncoder(w).Encode(PublicationStats())
			return
		}
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		var ack PublicationAck
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&ack); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		status := fs.AcknowledgePublication(ack)
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": status != "rejected", "status": status})
	}
}
