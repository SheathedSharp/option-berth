package runsreg

import "testing"

func TestActiveCountExcludesStopping(t *testing.T) {
	r := New()
	r.Register(Record{PID: 1, Name: "live"})
	r.Register(Record{PID: 2, Name: "stopping"})
	r.Stopping([]int{2})
	if got := r.ActiveCount(); got != 1 {
		t.Fatalf("active = %d, want 1", got)
	}
}
