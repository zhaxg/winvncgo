package tasks

import (
	"testing"
	"time"
)

func TestRotationDue(t *testing.T) {
	cases := []struct {
		name    string
		age     time.Duration
		hasConn bool
		wantDue bool
	}{
		{"空闲且超半小时", 31 * time.Minute, false, true},
		{"空闲恰好半小时", 30 * time.Minute, false, true},
		{"空闲但未满半小时", 29 * time.Minute, false, false},
		{"超龄但有活跃连接", 31 * time.Minute, true, false},
		{"有连接且未超龄", 10 * time.Minute, true, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := rotationDue(c.age, c.hasConn); got != c.wantDue {
				t.Errorf("rotationDue(%v, %v) = %v, want %v", c.age, c.hasConn, got, c.wantDue)
			}
		})
	}
}
