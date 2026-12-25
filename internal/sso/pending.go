package sso

import (
	"container/list"
	"sync"
	"time"
)

// Pending holds what requests from nobody in particular leave behind for a
// while: a sign-in under way, a message for the page a browser is on its way to.
// Each is named by an id, lasts as long as the others, and is taken once.
//
// Anybody who can reach the server can add to one, so it is bounded, and full it
// lets go of the oldest rather than refusing the newcomer. Refusing would let
// very little do a lot: as many requests as it holds, once in each lifetime, and
// nobody signs in at all. This way somebody has to send that many again in the
// few seconds each honest sign-in takes, and keep it up.
type Pending[T any] struct {
	ttl  time.Duration
	most int

	mu sync.Mutex
	m  map[string]*list.Element
	// order is the same entries, oldest first. They all last equally long, so
	// that is also the order they end in, and nothing has to look past the first
	// one that has not: adding costs the same however many there are.
	order *list.List
}

type pending[T any] struct {
	id      string
	v       T
	expires time.Time
}

// NewPending keeps at most that many, each for ttl.
func NewPending[T any](ttl time.Duration, most int) *Pending[T] {
	return &Pending[T]{ttl: ttl, most: most, m: map[string]*list.Element{}, order: list.New()}
}

// Put adds v under an id nobody else has.
func (p *Pending[T]) Put(id string, v T) {
	p.mu.Lock()
	defer p.mu.Unlock()
	// Read under the lock, so that the order of the list is the order of time.
	now := time.Now()
	p.sweep(now)
	for p.order.Len() >= p.most {
		p.remove(p.order.Front())
	}
	p.m[id] = p.order.PushBack(&pending[T]{id: id, v: v, expires: now.Add(p.ttl)})
}

// Take is what was put there, once, if it has not expired.
func (p *Pending[T]) Take(id string) (T, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	var none T
	e, ok := p.m[id]
	if !ok {
		return none, false
	}
	v := p.remove(e)
	if time.Now().After(v.expires) {
		return none, false
	}
	return v.v, true
}

// Sweep drops what has expired. Put does as much, so this is for when nothing is
// being put.
func (p *Pending[T]) Sweep() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.sweep(time.Now())
}

// Len is how many are kept.
func (p *Pending[T]) Len() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.order.Len()
}

func (p *Pending[T]) sweep(now time.Time) {
	for e := p.order.Front(); e != nil && now.After(e.Value.(*pending[T]).expires); e = p.order.Front() {
		p.remove(e)
	}
}

func (p *Pending[T]) remove(e *list.Element) *pending[T] {
	v := p.order.Remove(e).(*pending[T])
	delete(p.m, v.id)
	return v
}
