package backend

import (
	"testing"
	"time"

	"github.com/hyp3rd/hypercache/internal/cluster"
)

func TestParseSeedSpec(t *testing.T) {
	t.Parallel()

	tests := map[string]seedSpec{
		"node-1@10.0.0.1:7946": {id: "node-1", addr: "10.0.0.1:7946"},
		"10.0.0.1:7946":        {addr: "10.0.0.1:7946"},
		" node-2 @ host:7946 ": {id: "node-2", addr: "host:7946"},
		"  host:7946  ":        {addr: "host:7946"},
		"@host:7946":           {addr: "host:7946"},
		"id@with@signs@host:1": {id: "id", addr: "with@signs@host:1"},
	}

	for raw, want := range tests {
		if got := parseSeedSpec(raw); got != want {
			t.Errorf("parseSeedSpec(%q): got %+v, want %+v", raw, got, want)
		}
	}
}

// A seed that keeps failing is retried less and less often, never less
// often than the ceiling, and at once after it answers.
func TestSeedBook_BacksOffAndRecovers(t *testing.T) {
	t.Parallel()

	var book seedBook

	spec := seedSpec{addr: "seed:7946"}
	delay := func(failures int) time.Duration { return time.Duration(failures) * time.Minute }

	book.add(spec)
	book.add(spec) // a second add of the same address changes nothing

	if got := book.list(); len(got) != 1 {
		t.Fatalf("seeds after adding the same address twice: %d", len(got))
	}

	now := time.Now()

	if due := book.due([]seedSpec{spec}, now); len(due) != 1 {
		t.Fatalf("a seed never tried must be due")
	}

	book.failed(spec.addr, now, delay)

	if due := book.due([]seedSpec{spec}, now.Add(30*time.Second)); len(due) != 0 {
		t.Fatalf("a seed that just failed was due again before its delay")
	}

	if due := book.due([]seedSpec{spec}, now.Add(61*time.Second)); len(due) != 1 {
		t.Fatalf("a failed seed was not due after its delay")
	}

	book.failed(spec.addr, now, delay) // second failure: the delay grows

	if due := book.due([]seedSpec{spec}, now.Add(90*time.Second)); len(due) != 0 {
		t.Fatalf("the delay did not grow with repeated failures")
	}

	book.answered(spec.addr)

	if due := book.due([]seedSpec{spec}, now); len(due) != 1 {
		t.Fatalf("a seed that answered must be due at once the next time it is needed")
	}

	book.remove(spec.addr)

	if got := book.list(); len(got) != 0 {
		t.Fatalf("a removed seed is still listed")
	}
}

func TestSeedBook_OneRoundAtATime(t *testing.T) {
	t.Parallel()

	var book seedBook

	if !book.beginRound() {
		t.Fatalf("the first round was refused")
	}

	if book.beginRound() {
		t.Fatalf("a second round started while the first was running")
	}

	book.endRound()

	if !book.beginRound() {
		t.Fatalf("a round was refused after the previous one ended")
	}
}

func TestSeedRetryDelay(t *testing.T) {
	t.Parallel()

	dm := &DistMemory{gossipInterval: time.Second}

	want := []time.Duration{time.Second, time.Second, 2 * time.Second, 4 * time.Second, 8 * time.Second, 16 * time.Second, seedRetryCeiling}

	for failures, expected := range want {
		if got := dm.seedRetryDelay(failures); got != expected {
			t.Errorf("after %d failures: got %v, want %v", failures, got, expected)
		}
	}

	if got := dm.seedRetryDelay(1000); got != seedRetryCeiling {
		t.Errorf("after many failures: got %v, want the ceiling %v", got, seedRetryCeiling)
	}
}

// A gossip entry is turned into a claim only when it could be a real one.
func TestGossipClaim_Validation(t *testing.T) {
	t.Parallel()

	now := time.Now()
	valid := GossipMember{ID: "n1", Address: "host:7946", State: "alive", Incarnation: 3, APIURL: "http://host:8080"}

	claim, ok := gossipClaim(&valid, now)
	if !ok || claim.ID != "n1" || claim.APIURL != "http://host:8080" || claim.Incarnation != 3 {
		t.Fatalf("a valid entry was rejected or altered: %+v ok=%v", claim, ok)
	}

	reject := map[string]func(m *GossipMember){
		"no id":            func(m *GossipMember) { m.ID = "" },
		"no address":       func(m *GossipMember) { m.Address = "" },
		"unknown state":    func(m *GossipMember) { m.State = "undead" },
		"empty state":      func(m *GossipMember) { m.State = "" },
		"zero incarnation": func(m *GossipMember) { m.Incarnation = 0 },
		"negative age":     func(m *GossipMember) { m.State = "dead"; m.DeadForMs = -1 },
		"oversized id":     func(m *GossipMember) { m.ID = string(make([]byte, maxGossipIDLength+1)) },
	}

	for name, mutate := range reject {
		entry := valid
		mutate(&entry)

		if _, ok := gossipClaim(&entry, now); ok {
			t.Errorf("%s: the entry was accepted", name)
		}
	}

	// A death is dated by its age; an absurd age is capped, not trusted.
	dead := valid

	dead.State = "dead"
	dead.DeadForMs = (10 * time.Second).Milliseconds()

	claim, _ = gossipClaim(&dead, now)
	if got := now.Sub(claim.StateSince); got != 10*time.Second {
		t.Fatalf("death dated %v ago, want 10s", got)
	}

	dead.DeadForMs = 1 << 62

	claim, ok = gossipClaim(&dead, now)
	if !ok || now.Sub(claim.StateSince) > 366*24*time.Hour {
		t.Fatalf("an absurd age was not capped: %v", now.Sub(claim.StateSince))
	}
}

// A death travels as an age in whole milliseconds and is dated again on
// arrival, so each hop makes it look a little younger than it is. A node
// that has just forgotten a member would learn it again from a peer whose
// copy is a few milliseconds from expiring, and forget it again at once.
// A death this node holds no record of is therefore learned only while it
// has a real part of its retention left.
func TestMergeGossip_DoesNotLearnADeathAboutToBeForgotten(t *testing.T) {
	t.Parallel()

	const retention = 10 * time.Second

	transport := NewInProcessTransport()
	dm := ownViewNode(t, transport, transport, "keeper", []string{"keeper"}, WithDistDeadMemberRetention(retention))

	notice := func(id string, age time.Duration) []GossipMember {
		return []GossipMember{{ID: id, Address: id + ":7946", State: "dead", Incarnation: 3, DeadForMs: age.Milliseconds()}}
	}

	dm.mergeGossip(notice("nearly-forgotten", retention-50*time.Millisecond))

	if _, known := dm.membership.Get("nearly-forgotten"); known {
		t.Fatalf("a death 50 ms from the end of its retention was learned")
	}

	dm.mergeGossip(notice("past-retention", retention+time.Second))

	if _, known := dm.membership.Get("past-retention"); known {
		t.Fatalf("a death older than the retention was learned")
	}

	dm.mergeGossip(notice("recent", retention/2))

	recent, known := dm.membership.Get("recent")
	if !known || recent.State != cluster.NodeDead {
		t.Fatalf("a death halfway through its retention was not learned: %+v", recent)
	}

	// A member this node already holds dead keeps its record whatever
	// the notice says about its age, and takes the earlier date.
	held := recent.StateSince

	dm.mergeGossip(notice("recent", retention-50*time.Millisecond))

	again, known := dm.membership.Get("recent")
	if !known || !again.StateSince.Before(held) {
		t.Fatalf("a held death did not take the earlier date of a notice: held since %v, now %v (known=%v)", held, again.StateSince, known)
	}
}
