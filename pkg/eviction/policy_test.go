package eviction

import (
	"reflect"
	"slices"
	"strconv"
	"testing"
)

// sequence is a small deterministic generator for test inputs. The tests
// need the same sequence on every run, not unpredictability.
type sequence struct {
	state int
}

// below returns the next value of the sequence, in [0, limit).
func (s *sequence) below(limit int) int {
	const (
		multiplier = 1103515245
		increment  = 12345
		modulus    = 1 << 31
		lowBits    = 8
	)

	s.state = (s.state*multiplier + increment) % modulus
	if s.state < 0 {
		s.state = -s.state
	}

	// The low bits of this kind of generator repeat quickly.
	return (s.state >> lowBits) % limit
}

// modelEntry is one key of the reference model the policies are checked
// against: a plain slice that is searched in full on every operation.
type modelEntry struct {
	key        string
	stamp      uint64
	referenced bool
}

// policyModel is a slow, obviously correct version of a policy.
type policyModel struct {
	entries []modelEntry
	// pick returns the index of the entry to evict next.
	pick func(entries []modelEntry) int
	// write updates an entry that is written again.
	write func(entry *modelEntry, stamp uint64)
	// spare reports whether the picked entry gets another chance, and
	// updates it when it does.
	spare func(entry *modelEntry, stamp uint64) bool
}

func (m *policyModel) indexOf(key string) int {
	return slices.IndexFunc(m.entries, func(entry modelEntry) bool { return entry.key == key })
}

func (m *policyModel) touch(key string, stamp uint64) {
	index := m.indexOf(key)
	if index < 0 {
		m.entries = append(m.entries, modelEntry{key: key, stamp: stamp})

		return
	}

	m.write(&m.entries[index], stamp)
}

func (m *policyModel) remove(key string) bool {
	index := m.indexOf(key)
	if index < 0 {
		return false
	}

	m.entries = slices.Delete(m.entries, index, index+1)

	return true
}

func (m *policyModel) evict(stamp uint64) (string, bool) {
	if len(m.entries) == 0 {
		return "", false
	}

	index := m.pick(m.entries)
	if m.spare != nil && m.spare(&m.entries[index], stamp) {
		return "", false
	}

	key := m.entries[index].key

	m.entries = slices.Delete(m.entries, index, index+1)

	return key, true
}

// oldestIndex returns the index of the entry with the lowest stamp.
func oldestIndex(entries []modelEntry) int {
	best := 0

	for i, entry := range entries {
		if entry.stamp < entries[best].stamp {
			best = i
		}
	}

	return best
}

func newLRUModel() *policyModel {
	return &policyModel{
		pick:  oldestIndex,
		write: func(entry *modelEntry, stamp uint64) { entry.stamp = stamp },
	}
}

func newClockModel() *policyModel {
	return &policyModel{
		pick:  oldestIndex,
		write: func(entry *modelEntry, _ uint64) { entry.referenced = true },
		spare: func(entry *modelEntry, stamp uint64) bool {
			if !entry.referenced {
				return false
			}

			entry.referenced = false
			entry.stamp = stamp

			return true
		},
	}
}

// policyCase pairs a policy with its reference model. The frequency
// policies and ARC have none here: their order depends on more than the
// stamps of the keys held, and each is checked against a model of its
// own, in policy_lfu_test.go and policy_arc_test.go. What "cawolfu"
// adds to the frequency policy is covered in cawolfu_test.go and
// sketch_test.go.
type policyCase struct {
	name      string
	newPolicy func() policy
	newModel  func() *policyModel
}

// testShare is the share of a cache's capacity the policies of the
// tests are built for, where a policy asks for one.
const testShare = 64

func policyCases() []policyCase {
	return []policyCase{
		{name: AlgorithmLRU, newPolicy: newLRUPolicy, newModel: newLRUModel},
		{name: AlgorithmClock, newPolicy: newClockPolicy, newModel: newClockModel},
		{name: AlgorithmLFU, newPolicy: func() policy { return newLFUPolicy(&lfuAge{}) }},
		{name: AlgorithmCAWOLFU, newPolicy: func() policy { return newCAWOLFUPolicy(&lfuAge{}, testShare) }},
		{name: AlgorithmARC, newPolicy: func() policy { return newARCPolicy(testShare) }},
	}
}

// checkPolicyAgainstModel fails the test when the policy and the model
// disagree on what they hold or on which key goes next.
func checkPolicyAgainstModel(t *testing.T, step int, subject policy, model *policyModel) {
	t.Helper()

	if subject.size() != len(model.entries) {
		t.Fatalf("step %d: policy holds %d keys, model holds %d", step, subject.size(), len(model.entries))
	}

	held := make(map[string]struct{}, subject.size())
	subject.each(func(key string) { held[key] = struct{}{} })

	for _, entry := range model.entries {
		if _, ok := held[entry.key]; !ok {
			t.Fatalf("step %d: policy lost key %q", step, entry.key)
		}
	}

	candidate, ok := subject.candidate()
	if ok != (len(model.entries) > 0) {
		t.Fatalf("step %d: candidate reported %v with %d keys held", step, ok, len(model.entries))
	}

	if !ok {
		return
	}

	next := model.entries[model.pick(model.entries)]
	if candidate.stamp != next.stamp {
		t.Fatalf("step %d: candidate stamp %d, model expects %d (key %q)", step, candidate.stamp, next.stamp, next.key)
	}
}

// TestPolicy_MatchesReferenceModel drives every policy and its model
// with the same random sequence of writes, removals and evictions and
// requires them to agree after every step.
func TestPolicy_MatchesReferenceModel(t *testing.T) {
	t.Parallel()

	for _, tc := range policyCases() {
		if tc.newModel == nil {
			continue
		}

		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			drivePolicyAndModel(t, tc.newPolicy(), tc.newModel())
		})
	}
}

// drivePolicyAndModel applies one random sequence of operations to a
// policy and to its model and compares them after every step.
func drivePolicyAndModel(t *testing.T, subject policy, model *policyModel) {
	t.Helper()

	const (
		steps    = 40_000
		universe = 48
	)

	var (
		rng   = &sequence{state: 7}
		stamp uint64
	)

	for step := range steps {
		stamp++

		key := "key-" + strconv.Itoa(rng.below(universe))

		switch roll := rng.below(100); {
		case roll < 55:
			model.touch(key, stamp)
			subject.touch(key, stamp)

		case roll < 70:
			if subject.remove(key) != model.remove(key) {
				t.Fatalf("step %d: remove(%q) disagrees with the model", step, key)
			}

		default:
			want, wantOK := model.evict(stamp)

			got, gotOK := subject.evict(stamp)
			if got != want || gotOK != wantOK {
				t.Fatalf("step %d: evict = (%q, %v), model expects (%q, %v)", step, got, gotOK, want, wantOK)
			}
		}

		checkPolicyAgainstModel(t, step, subject, model)
	}
}

// TestPolicy_TouchReportsNewKeys pins the result the tracker uses to
// count keys: a key is reported as added exactly once.
func TestPolicy_TouchReportsNewKeys(t *testing.T) {
	t.Parallel()

	for _, tc := range policyCases() {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			subject := tc.newPolicy()

			first := subject.touch("a", 1)
			if !first.added || first.dropped {
				t.Fatalf("first write: got %+v, want added without a dropped key", first)
			}

			second := subject.touch("a", 2)
			if second.added || second.dropped {
				t.Fatalf("second write: got %+v, want neither added nor dropped", second)
			}
		})
	}
}

// TestPolicy_ResetForgetsEverything checks that a reset policy behaves
// like a new one.
func TestPolicy_ResetForgetsEverything(t *testing.T) {
	t.Parallel()

	for _, tc := range policyCases() {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			subject := tc.newPolicy()

			var stamp uint64

			for i := range 100 {
				stamp++

				subject.touch("key-"+strconv.Itoa(i), stamp)
			}

			subject.reset()

			requireEmptyPolicy(t, subject)

			if result := subject.touch("key-1", stamp+1); !result.added {
				t.Fatal("a key written after reset must count as new")
			}
		})
	}
}

// requireEmptyPolicy fails the test when a policy still holds a key.
func requireEmptyPolicy(t *testing.T, subject policy) {
	t.Helper()

	if subject.size() != 0 {
		t.Fatalf("the policy holds %d keys, want none", subject.size())
	}

	if _, ok := subject.candidate(); ok {
		t.Fatal("an empty policy has no candidate")
	}

	if key, ok := subject.evict(1); ok {
		t.Fatalf("an empty policy evicted %q", key)
	}
}

// TestClockPolicy_SparesReferencedKeyOnce checks the second chance: a
// key written again survives the hand once, then leaves like any other.
func TestClockPolicy_SparesReferencedKeyOnce(t *testing.T) {
	t.Parallel()

	subject := newClockPolicy()
	subject.touch("a", 1)
	subject.touch("b", 2)
	subject.touch("a", 3) // sets the reference bit; "a" keeps its place

	if key, ok := subject.evict(4); ok {
		t.Fatalf("the hand must pass the referenced key first, got victim %q", key)
	}

	if key, ok := subject.evict(5); !ok || key != "b" {
		t.Fatalf("second evict: got (%q, %v), want b", key, ok)
	}

	if key, ok := subject.evict(6); !ok || key != "a" {
		t.Fatalf("third evict: got (%q, %v), want a", key, ok)
	}
}

// TestNode_PolicyFieldsCostNoMemory checks that the fields the frequency
// policy and ARC keep in a node fit into the room the alignment of the
// node leaves over. The least-recently-written and the second-chance
// policy use the same node, and must not pay for fields they never
// read.
//
// The node ends with the machine word that holds the reference bit of
// the second-chance policy. As long as that is so, whatever was added
// after the bit shares its word.
func TestNode_PolicyFieldsCostNoMemory(t *testing.T) {
	t.Parallel()

	var (
		nodeType = reflect.TypeFor[node]()
		word     = reflect.TypeFor[uintptr]().Size()
	)

	referenced, found := nodeType.FieldByName("referenced")
	if !found {
		t.Fatal("the node has no reference bit to measure from")
	}

	if got, want := nodeType.Size(), (referenced.Offset/word+1)*word; got != want {
		t.Fatalf("a node takes %d bytes, want %d: the word of the reference bit must be its last", got, want)
	}
}

// TestKeyList_ReusesReleasedNodes checks that a list at a steady size
// stops allocating: the node of a dropped key serves the next one.
func TestKeyList_ReusesReleasedNodes(t *testing.T) {
	t.Parallel()

	var list keyList

	first := list.obtain("a", 1)
	list.pushFront(first)
	list.unlink(first)
	list.release(first)

	second := list.obtain("b", 2)
	if second != first {
		t.Fatal("a released node must serve the next key")
	}

	if second.key != "b" || second.stamp != 2 || second.referenced || second.prev != nil || second.next != nil {
		t.Fatalf("a reused node must carry nothing of its previous key: %+v", second)
	}

	// Beyond the limit, released nodes are left to the collector.
	for i := range 2 * spareNodeLimit {
		list.release(&node{key: "spare-" + strconv.Itoa(i)})
	}

	if list.spares != spareNodeLimit {
		t.Fatalf("the list keeps %d spare nodes, want at most %d", list.spares, spareNodeLimit)
	}
}
