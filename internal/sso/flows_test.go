package sso

import (
	"strings"
	"testing"
	"testing/synctest"
	"time"
	"unsafe"
)

// Anybody can begin a sign-in, so how many are kept cannot be up to them. The
// ones let go are the oldest: whoever just clicked the button is let through.
func TestSignInsUnderWayAreBoundedAndTheNewestAreKept(t *testing.T) {
	const most, over = 4096, 10
	f := NewFlows()
	var ids []string
	for range most + over {
		id, _, err := f.Begin("/")
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
	}
	if n := f.Len(); n != most {
		t.Errorf("%d are kept; want %d", n, most)
	}
	for i, id := range ids {
		if _, ok := f.Take(id); ok != (i >= over) {
			t.Fatalf("number %d of %d: kept = %v", i, len(ids), ok)
		}
	}
	if n := f.Len(); n != 0 {
		t.Errorf("%d are left after all were taken", n)
	}
}

// An abandoned sign-in is over when its time is, whether or not anything has
// swept it away by then.
func TestAnExpiredSignInIsNotReturned(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := NewFlows()
		old, _, err := f.Begin("/")
		if err != nil {
			t.Fatal(err)
		}
		time.Sleep(FlowTTL / 2)
		young, _, err := f.Begin("/")
		if err != nil {
			t.Fatal(err)
		}
		time.Sleep(FlowTTL/2 + time.Second)
		if _, ok := f.Take(old); ok {
			t.Error("a sign-in was completed after its time")
		}
		f.Sweep()
		if _, ok := f.Take(young); !ok {
			t.Error("one that still had time was swept away")
		}
	})
}

// What is kept for a sign-in is kept at the caller's word, so its size is not
// up to the caller.
func TestAnOverlongReturnIsNotKept(t *testing.T) {
	const most = 2048
	fits := "/" + strings.Repeat("a", most-1)
	for in, want := range map[string]string{fits: fits, fits + "a": "/"} {
		_, fl, err := NewFlows().Begin(in)
		if err != nil {
			t.Fatal(err)
		}
		if fl.Return != want {
			t.Errorf("a return of %d bytes became one of %d; want %d", len(in), len(fl.Return), len(want))
		}
	}
	// Nor by what it was cut from: a query value is a piece of the address it
	// came in, and holds all of it.
	address := "/a&x=" + strings.Repeat("a", 1<<20)
	_, fl, err := NewFlows().Begin(address[:2])
	if err != nil {
		t.Fatal(err)
	}
	if fl.Return != "/a" || unsafe.StringData(fl.Return) == unsafe.StringData(address) {
		t.Errorf("a return of %q holds the whole address it was in", fl.Return)
	}
}

// Adding looks no further than the first entry that still has time. Shown with
// one that could not be there by itself, expired behind one that is not: a walk
// over them all would find it.
func TestAddingDoesNotWalkWhatIsStillGood(t *testing.T) {
	p := NewPending[int](time.Minute, 10)
	for i, id := range []string{"expired", "good", "behind it"} {
		p.Put(id, i)
	}
	for _, id := range []string{"expired", "behind it"} {
		p.m[id].Value.(*pending[int]).expires = time.Now().Add(-time.Second)
	}
	p.Put("new", 3)
	for id, want := range map[string]bool{"expired": false, "good": true, "behind it": true, "new": true} {
		if _, ok := p.m[id]; ok != want {
			t.Errorf("%q is kept = %v; want %v", id, ok, want)
		}
	}
	if len(p.m) != p.order.Len() {
		t.Errorf("%d by id and %d in order", len(p.m), p.order.Len())
	}
}
