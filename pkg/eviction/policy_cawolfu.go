package eviction

// cawolfuPolicy is the frequency policy with a memory that outlives
// eviction. See CAWOLFU for why it exists.
//
// It ranks keys exactly as lfuPolicy does, with one difference: a key
// that is added does not start at one write, but at the number of
// writes the sketch has seen for it lately, at most sketchCounterMax.
// A key that was evicted and is written again therefore comes back
// ahead of the keys that are new.
//
// Every shard has a sketch of its own, sized for the shard's share of
// the cache's capacity: 16 bytes for every key of the share, rounded up
// to a power of two, and no less than 64 bytes. It is allocated as the
// shard fills. A tracker that was told no capacity gives its shards no
// share; the policy then keeps no sketch and ranks keys as lfuPolicy
// does.
type cawolfuPolicy struct {
	lfuPolicy

	sketch frequencySketch
}

// newCAWOLFUPolicy returns an empty policy for a shard that share keys
// of the cache's capacity fall to.
func newCAWOLFUPolicy(age *lfuAge, share int) *cawolfuPolicy {
	created := &cawolfuPolicy{nodes: make(map[string]*node), age: age}

	created.sketch.resize(share)

	return created
}

// newCAWOLFUPolicies returns the policies of one tracker. They share
// one age, like the frequency policies they are built on, and have a
// sketch each.
func newCAWOLFUPolicies(shards, share int) []policy {
	var (
		age      = &lfuAge{}
		policies = make([]policy, shards)
	)

	for i := range policies {
		policies[i] = newCAWOLFUPolicy(age, share)
	}

	return policies
}

func (p *cawolfuPolicy) touch(key string, stamp uint64) touched {
	n, held := p.nodes[key]
	if held {
		p.sketch.record(key)
		p.rewrite(n, stamp)

		return touched{}
	}

	p.sketch.fit(len(p.nodes) + 1)

	// The sketch counts this write too, so the estimate is at least
	// one, unless the sketch keeps no counters or has just halved them.
	p.add(key, stamp, max(p.sketch.record(key), 1))

	return touched{added: true}
}

// reset forgets every key, and what the sketch remembers of the keys
// that were written before.
func (p *cawolfuPolicy) reset() {
	p.lfuPolicy.reset()
	p.sketch.clear()
}

// apportion sizes the sketch for a new share of the cache's capacity.
func (p *cawolfuPolicy) apportion(share int) {
	p.sketch.resize(share)
}
