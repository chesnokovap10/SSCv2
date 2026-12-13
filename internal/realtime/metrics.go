package realtime

import (
	"fmt"
	"sync/atomic"
	"time"
)

// Histogram has one writer on each audio stage and a periodic snapshot reader.
// All samples above 100ms share the overflow bucket, with max tracked separately.
type Histogram struct {
	bins [101]atomic.Uint32
	peak atomic.Int64
}

func (h *Histogram) Observe(d time.Duration) {
	if d < 0 {
		return
	}
	h.bins[min(d/time.Millisecond, 100)].Add(1)
	for old := h.peak.Load(); int64(d) > old; old = h.peak.Load() {
		if h.peak.CompareAndSwap(old, int64(d)) {
			break
		}
	}
}

// Snapshot returns p50/p95/p99 (millisecond buckets) followed by the peak.
func (h *Histogram) Snapshot() string {
	var bins [101]uint32
	var total uint32
	for i := range bins {
		bins[i] = h.bins[i].Swap(0)
		total += bins[i]
	}
	peak := time.Duration(h.peak.Swap(0))
	if total == 0 {
		return "-"
	}
	quant := func(percent uint32) int {
		var n uint32
		for i, v := range bins {
			n += v
			if n*100 >= total*percent {
				return i
			}
		}
		return 100
	}
	return fmt.Sprintf("%d/%d/%d/%.2f", quant(50), quant(95), quant(99), float64(peak)/1e6)
}
