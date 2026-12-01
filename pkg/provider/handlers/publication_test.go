package handlers

import (
	"context"
	"testing"
)

func publicationHold(seq int) SoleHold {
	return SoleHold{
		IP:        "10.0.0.9",
		StateKey:  "user-9-home_timeline",
		StateType: "home_timeline",
		Namespace: "user:9",
		Seq:       seq,
		Keep:      true,
		Container: "timeline-a",
	}
}

func ackFrom(ticket PublicationTicket) PublicationAck {
	return PublicationAck{
		Ticket:     ticket.ID,
		Key:        ticket.Key,
		Version:    ticket.Version,
		Epoch:      ticket.Epoch,
		Generation: ticket.Generation,
		IP:         ticket.IP,
		Container:  ticket.Container,
	}
}

func TestPublicationAckBeforeHoldDoesNotRecreateIt(t *testing.T) {
	fs := newTimelineBudgetStore(t)
	hold := publicationHold(11)
	ticket, ok := fs.RegisterPublicationTicket(hold)
	if !ok {
		t.Fatal("ticket")
	}
	if status := fs.AcknowledgePublication(ackFrom(ticket)); status != "early" {
		t.Fatalf("status %s", status)
	}
	fs.NoteSoleHold(hold)
	if _, exists := fs.soleHolds[hold.IP]; exists {
		t.Fatal("late registration recreated a backed hold")
	}
	if contains(fs.dependentContainers, hold.IP) {
		t.Fatal("backed container stayed ineligible")
	}
}

func TestStalePublicationDoesNotClearANewerHold(t *testing.T) {
	fs := newTimelineBudgetStore(t)
	current := publicationHold(12)
	fs.NoteSoleHold(current)
	old := publicationHold(11)
	ticket, ok := fs.RegisterPublicationTicket(old)
	if !ok {
		t.Fatal("ticket")
	}
	if status := fs.AcknowledgePublication(ackFrom(ticket)); status != "stale" {
		t.Fatalf("status %s", status)
	}
	got := fs.soleHolds[current.IP]
	if got.Seq != 12 {
		t.Fatalf("hold %+v", got)
	}
}

func TestDuplicatePublicationAckIsIdempotent(t *testing.T) {
	fs := newTimelineBudgetStore(t)
	hold := publicationHold(4)
	fs.NoteSoleHold(hold)
	ticket, _ := fs.RegisterPublicationTicket(hold)
	if status := fs.AcknowledgePublication(ackFrom(ticket)); status != "retired" {
		t.Fatalf("first %s", status)
	}
	if status := fs.AcknowledgePublication(ackFrom(ticket)); status != "idempotent" {
		t.Fatalf("second %s", status)
	}
	if _, exists := fs.soleHolds[hold.IP]; exists {
		t.Fatal("duplicate ack changed the reservation")
	}
}

func TestPublicationAckLeavesAnotherKeyReserved(t *testing.T) {
	fs := newTimelineBudgetStore(t)
	home := publicationHold(2)
	user := publicationHold(3)
	user.StateKey = "user-9-user_timeline"
	user.StateType = "user_timeline"
	fs.NoteSoleHold(home)
	fs.NoteSoleHold(user)
	ticket, _ := fs.RegisterPublicationTicket(home)
	if status := fs.AcknowledgePublication(ackFrom(ticket)); status != "retired" {
		t.Fatalf("status %s", status)
	}
	got := fs.soleHolds[home.IP]
	if got.StateKey != user.StateKey || got.Seq != 3 {
		t.Fatalf("remaining %+v", got)
	}
	if !contains(fs.dependentContainers, home.IP) {
		t.Fatal("the other key became eligible")
	}
}

func TestPublicationAckDoesNotReleaseAnActiveClaim(t *testing.T) {
	fs := newTimelineBudgetStore(t)
	function := fs.deployedFunctions["timeline"]
	delete(function.idleReplicas, "timeline-a")
	function.activeReplicas["timeline-a"] = "10.0.0.9"
	hold := publicationHold(5)
	fs.NoteSoleHold(hold)
	ticket, _ := fs.RegisterPublicationTicket(hold)
	if status := fs.AcknowledgePublication(ackFrom(ticket)); status != "retired" {
		t.Fatalf("status %s", status)
	}
	if function.activeReplicas["timeline-a"] != "10.0.0.9" {
		t.Fatalf("active claim changed: %+v", function.activeReplicas)
	}
	if _, idle := function.idleReplicas["timeline-a"]; idle {
		t.Fatal("ack returned the in-flight replica to idle")
	}
	if _, exists := fs.soleHolds[hold.IP]; exists {
		t.Fatal("sole hold remained after publication")
	}
}

func TestLostPublicationAckCanBeRetried(t *testing.T) {
	fs := newTimelineBudgetStore(t)
	hold := publicationHold(6)
	fs.NoteSoleHold(hold)
	ticket, _ := fs.RegisterPublicationTicket(hold)
	ack := ackFrom(ticket)
	if status := fs.AcknowledgePublication(ack); status != "retired" {
		t.Fatalf("status %s", status)
	}
	if status := fs.AcknowledgePublication(ack); status != "idempotent" {
		t.Fatalf("retry %s", status)
	}
}

func TestPublicationAckRejectsTheWrongGeneration(t *testing.T) {
	fs := newTimelineBudgetStore(t)
	hold := publicationHold(7)
	fs.NoteSoleHold(hold)
	ticket, _ := fs.RegisterPublicationTicket(hold)
	fs.generation[hold.IP] = ticket.Generation + 1
	if status := fs.AcknowledgePublication(ackFrom(ticket)); status != "rejected" {
		t.Fatalf("status %s", status)
	}
	if fs.soleHolds[hold.IP].Seq != 7 {
		t.Fatal("rejected ack retired the replacement generation")
	}
}

func TestUnknownPublicationAckKeepsTheHold(t *testing.T) {
	fs := newTimelineBudgetStore(t)
	hold := publicationHold(8)
	fs.NoteSoleHold(hold)
	ack := PublicationAck{Ticket: "missing", Key: hold.StateKey, Version: 8, IP: hold.IP}
	if status := fs.AcknowledgePublication(ack); status != "rejected" {
		t.Fatalf("status %s", status)
	}
	if fs.soleHolds[hold.IP].Seq != 8 {
		t.Fatal("unknown ack retired the hold")
	}
}

func TestDirectClaimIssuesAPublicationTicket(t *testing.T) {
	fs := newTimelineBudgetStore(t)
	resolver := NewInvokeResolver(nil, nil, fs)
	body := []byte(`{"op":"update_home","state_key":"user-9-home_timeline","state_type":"home_timeline","namespace":"user:9","seq":2}`)
	hold, ok := SoleHoldFromRequest(body, "direct")
	if !ok {
		t.Fatal("hold")
	}
	ctx := WithPublicationBox(ContextWithSoleHold(context.Background(), hold))
	address, _, _, err := resolver.Resolve("timeline", "req", nil, "user-9-home_timeline", "2", false, false, "", ctx)
	if err != nil {
		t.Fatal(err)
	}
	ticket, ok := PublicationTicketFromContext(ctx)
	if !ok || ticket.Key != hold.StateKey || ticket.Version != 2 || ticket.IP == "" {
		t.Fatalf("ticket %+v ok=%t address=%s", ticket, ok, address.String())
	}
	if fs.soleHolds[ticket.IP].Seq != 2 {
		t.Fatalf("hold %+v", fs.soleHolds[ticket.IP])
	}
}
