package eviction

import "maps"

// algorithmEvictAttempts bounds how often the adapter asks a wrapped
// algorithm for a victim before it picks one itself.
const algorithmEvictAttempts = 4

// algorithmPolicy lets the tracker use an IAlgorithm, the form custom
// algorithms are registered in.
//
// An IAlgorithm has a capacity of its own and, once full, drops a key of
// its choosing on the next Set without saying which. The cache would
// keep storing that key and never evict it. The adapter therefore keeps
// its own record of the keys it handed over and never calls Set for a
// new key on a full algorithm: it asks for a victim first and reports
// it, so the cache removes it as well.
//
// The record also makes the adapter indifferent to an algorithm that
// misbehaves: a victim the adapter never handed over is ignored, and an
// algorithm that names no victim while holding keys has one chosen for
// it.
type algorithmPolicy struct {
	build     func(capacity int) (IAlgorithm, error)
	algorithm IAlgorithm
	keys      map[string]struct{}
	capacity  int
}

// newAlgorithmPolicy wraps the algorithm build returns for capacity
// keys. The algorithm needs room for at least one key to be of use.
func newAlgorithmPolicy(build func(capacity int) (IAlgorithm, error), capacity int) (*algorithmPolicy, error) {
	capacity = max(capacity, 1)

	algorithm, err := build(capacity)
	if err != nil {
		return nil, err
	}

	return &algorithmPolicy{
		build:     build,
		algorithm: algorithm,
		keys:      make(map[string]struct{}),
		capacity:  capacity,
	}, nil
}

func (p *algorithmPolicy) touch(key string, _ uint64) touched {
	if _, held := p.keys[key]; held {
		p.algorithm.Set(key, nil)

		return touched{}
	}

	result := touched{added: true}

	if len(p.keys) >= p.capacity {
		result.victim, result.dropped = p.evict(0)
	}

	p.algorithm.Set(key, nil)

	p.keys[key] = struct{}{}

	return result
}

func (p *algorithmPolicy) remove(key string) bool {
	if _, held := p.keys[key]; !held {
		return false
	}

	p.algorithm.Delete(key)
	delete(p.keys, key)

	return true
}

// evict always names a victim while the adapter holds keys.
func (p *algorithmPolicy) evict(uint64) (string, bool) {
	if len(p.keys) == 0 {
		return "", false
	}

	for range algorithmEvictAttempts {
		key, ok := p.algorithm.Evict()
		if !ok {
			continue
		}

		if _, held := p.keys[key]; held {
			delete(p.keys, key)

			return key, true
		}
	}

	for key := range p.keys {
		p.algorithm.Delete(key)
		delete(p.keys, key)

		return key, true
	}

	return "", false
}

// candidate cannot rank the wrapped algorithm's choice, which stays
// unknown until Evict is called. The adapter always runs as the only
// shard of its tracker, so any rank that marks it as not empty will do.
func (p *algorithmPolicy) candidate() (rank, bool) {
	if len(p.keys) == 0 {
		return rank{}, false
	}

	return rank{stamp: 1}, true
}

func (p *algorithmPolicy) size() int { return len(p.keys) }

func (p *algorithmPolicy) each(visit func(key string)) {
	for key := range p.keys {
		visit(key)
	}
}

func (p *algorithmPolicy) reset() {
	for key := range p.keys {
		p.algorithm.Delete(key)
	}

	p.keys = make(map[string]struct{})
}

// resize replaces the wrapped algorithm with one that has room for
// capacity keys, since an IAlgorithm cannot be resized. The keys move
// over in the order the old instance would have evicted them. An
// algorithm that ranks by recency keeps its order that way; whatever
// else an algorithm remembers about its keys, such as how often they
// were used, starts over.
func (p *algorithmPolicy) resize(capacity int) error {
	if capacity <= p.capacity {
		return nil
	}

	fresh, err := p.build(capacity)
	if err != nil {
		return err
	}

	pending := maps.Clone(p.keys)

	for range len(p.keys) + algorithmEvictAttempts {
		key, ok := p.algorithm.Evict()
		if !ok {
			break
		}

		if _, held := pending[key]; held {
			fresh.Set(key, nil)
			delete(pending, key)
		}
	}

	for key := range pending {
		fresh.Set(key, nil)
	}

	p.algorithm = fresh
	p.capacity = capacity

	return nil
}
