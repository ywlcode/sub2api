package upstreamstats

import (
	"testing"
	"time"
)

func TestDefaultCollectorIsInertWithoutRetainedSamples(t *testing.T) {
	if cap(Default.samples) != 0 {
		t.Fatal("retired default collector must not allocate a sample ring")
	}
	now := time.Now()
	Default.Record(1, 503, now)
	if Default.Snapshot([]int64{1}, now.Add(-time.Minute), now)[1].Total != 0 {
		t.Fatal("retired default collector must not retain responses")
	}
}
