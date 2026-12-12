package rpcstream

import (
	"testing"
)

func TestBoundedFIFOReleasesCancelledWaiter(t *testing.T) {
	q := callQueue{backlog: 2}
	var active []*callTicket
	for i := 0; i < httpCallSlots; i++ {
		active = append(active, q.enter())
	}
	first, next := q.enter(), q.enter()
	if first == nil || next == nil || q.enter() != nil {
		t.Fatal("wrong queue bound")
	}
	q.leave(first)
	last := q.enter()
	if last == nil {
		t.Fatal("cancelled waiter retained capacity")
	}
	q.leave(active[0])
	select {
	case <-next.ready:
	default:
		t.Fatal("earliest live waiter not admitted")
	}
	select {
	case <-last.ready:
		t.Fatal("later waiter bypassed")
	default:
	}
	q.leave(next)
	<-last.ready
	q.leave(last)
	for _, a := range active[1:] {
		q.leave(a)
	}
	if q.active != 0 || len(q.wait) != 0 {
		t.Fatal("queue did not drain")
	}
}
