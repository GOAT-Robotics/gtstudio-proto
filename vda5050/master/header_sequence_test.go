package master

import "testing"

func TestDelayedHeaderNearZeroIsNotARestart(t *testing.T) {
	var q headerSeq
	q.admit(8, "2026-01-01T00:00:08Z")
	if q.admit(7, "2026-01-01T00:00:07Z") {
		t.Fatal("older state 7 accepted after state 8")
	}
}
