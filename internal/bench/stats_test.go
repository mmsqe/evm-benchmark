package bench

import (
	"testing"
	"time"
)

// blocksAt builds points for one second: n blocks stamped at ts, txs each.
func blocksAt(startHeight int64, ts time.Time, n, txs int) []blockPoint {
	points := make([]blockPoint, 0, n)
	for i := range n {
		points = append(points, blockPoint{Height: startHeight + int64(i), Txs: txs, At: ts})
	}
	return points
}

// TestBucketTPSIsBlockRateIndependent is the regression this metric exists for.
// The previous 5-block sliding window divided a window's transactions by the
// difference of two second-granularity block timestamps. A chain producing 15
// blocks/s fits a whole window inside one second, so the divisor was 0 (rate
// reported as 0) or a full second for ~0.3s of work (~3x understated) — which
// made allegro read ~6k against tempo's ~12.5k when it was doing ~25k.
//
// Two chains doing the same 24,000 tx/s must report the same rate whether that
// arrives as 3 fat blocks or 15 thin ones.
func TestBucketTPSIsBlockRateIndependent(t *testing.T) {
	base := time.Unix(1_700_000_000, 0)

	for _, tc := range []struct {
		name             string
		blocksPerSec     int
		txsPerBlock      int
		firstBlockHeight int64
	}{
		{"slow chain (tempo-like)", 3, 8000, 100},
		{"fast chain (allegro-like)", 15, 1600, 100},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var points []blockPoint
			height := tc.firstBlockHeight
			for sec := range 3 {
				points = append(points, blocksAt(height, base.Add(time.Duration(sec)*time.Second), tc.blocksPerSec, tc.txsPerBlock)...)
				height += int64(tc.blocksPerSec)
			}

			buckets := bucketTPS(points)
			if len(buckets) != 3 {
				t.Fatalf("active seconds = %d, want 3", len(buckets))
			}
			const want = 24000
			for _, b := range buckets {
				if b.Txs != want || b.Rate != want {
					t.Errorf("second %s = %d txs at %.0f tx/s, want %d", b.At, b.Txs, b.Rate, want)
				}
			}
			if got := meanTPS(buckets); got != want {
				t.Errorf("sustained = %.0f, want %d", got, want)
			}
			if got := medianTPS(buckets); got != want {
				t.Errorf("median = %.0f, want %d", got, want)
			}
		})
	}
}

// TestBucketTPSExcludesIdleEdges keeps the ramp-up and the idle tail out of the
// rate: DumpBlockStats walks from height 2 and stops only after num_idle empty
// blocks, so both ends are padded with empties that are not part of the load.
func TestBucketTPSExcludesIdleEdges(t *testing.T) {
	base := time.Unix(1_700_000_000, 0)
	var points []blockPoint
	points = append(points, blocksAt(1, base, 4, 0)...)                      // pre-load
	points = append(points, blocksAt(5, base.Add(time.Second), 2, 500)...)   // load
	points = append(points, blocksAt(7, base.Add(2*time.Second), 2, 300)...) // load
	points = append(points, blocksAt(9, base.Add(3*time.Second), 5, 0)...)   // idle tail

	buckets := bucketTPS(points)
	if len(buckets) != 2 {
		t.Fatalf("active seconds = %d, want 2 (idle edges dropped)", len(buckets))
	}
	if buckets[0].Txs != 1000 || buckets[1].Txs != 600 {
		t.Errorf("bucket rates = %d, %d; want 1000, 600", buckets[0].Txs, buckets[1].Txs)
	}
	if got := meanTPS(buckets); got != 800 {
		t.Errorf("sustained = %.0f, want 800 (1600 txs over 2 active seconds)", got)
	}
	// Head is what the report attributes the peak second to.
	if buckets[0].Head != 6 {
		t.Errorf("bucket head = %d, want the last block of that second (6)", buckets[0].Head)
	}
}

// TestBucketTPSKeepsInteriorStalls guards against flattering a chain that
// stalls mid-run: a second with blocks but no transactions inside the active
// window counts as a zero, it is not skipped.
func TestBucketTPSKeepsInteriorStalls(t *testing.T) {
	base := time.Unix(1_700_000_000, 0)
	var points []blockPoint
	points = append(points, blocksAt(1, base, 2, 900)...)
	points = append(points, blocksAt(3, base.Add(time.Second), 2, 0)...) // stall
	points = append(points, blocksAt(5, base.Add(2*time.Second), 2, 900)...)

	buckets := bucketTPS(points)
	if len(buckets) != 3 {
		t.Fatalf("active seconds = %d, want 3 (the stalled second counts)", len(buckets))
	}
	// Seconds carry 1800, 0, 1800 (two blocks each).
	if buckets[1].Txs != 0 {
		t.Errorf("stalled second = %d tx/s, want 0", buckets[1].Txs)
	}
	if got := meanTPS(buckets); got != 1200 {
		t.Errorf("sustained = %.0f, want 1200 (3600 txs over 3 seconds, stall included)", got)
	}
	if got := medianTPS(buckets); got != 1800 {
		t.Errorf("median of {0, 1800, 1800} = %.0f, want 1800", got)
	}
}

// TestBucketTPSCountsSecondsWithoutBlocks is the reth regression: full blocks
// ~18 s apart each counted as one second, so a run doing ~22k tx/s reported
// 384,998, in its averages and its peaks.
func TestBucketTPSCountsSecondsWithoutBlocks(t *testing.T) {
	base := time.Unix(1_700_000_000, 0)
	var points []blockPoint
	for i, txs := range []int{100, 300, 300, 100, 0} { // then an idle block
		points = append(points, blocksAt(int64(i+1), base.Add(time.Duration(3*i)*time.Second), 1, txs)...)
	}

	buckets := bucketTPS(points)
	if len(buckets) != 10 {
		t.Fatalf("active seconds = %d, want 10 (blocks 3 s apart over 9 s)", len(buckets))
	}
	if b := buckets[1]; b.Txs != 0 || b.Head != 0 || !b.At.Equal(base.Add(time.Second)) {
		t.Errorf("second without a block = %+v, want an empty bucket at %s", b, base.Add(time.Second))
	}
	if got := meanTPS(buckets); got != 80 {
		t.Errorf("sustained = %.0f, want 80 (800 txs over 10 seconds)", got)
	}
	if got := fullSecondTPS(buckets); got != 75 {
		t.Errorf("full_second = %.0f, want 75 (600 txs over 8 interior seconds)", got)
	}
	// Each block's second spreads its transactions until the next block.
	for i, want := range map[int]float64{0: 100.0 / 3, 1: 0, 3: 100, 9: 100.0 / 3} {
		if got := buckets[i].Rate; got != want {
			t.Errorf("second %d rate = %.2f, want %.2f", i, got, want)
		}
	}
}

// TestDrainBucketsCoverSecondsAfterTheSend: the seconds shared with transaction
// intake are left out, and so is the partial last second.
func TestDrainBucketsCoverSecondsAfterTheSend(t *testing.T) {
	base := time.Unix(1_700_000_000, 0)
	var points []blockPoint
	for i, txs := range []int{100, 200, 300, 400, 500, 50} {
		points = append(points, blocksAt(int64(i+1), base.Add(time.Duration(i)*time.Second), 1, txs)...)
	}
	buckets := bucketTPS(points)

	// The sender finished during the second of block 2: blocks 3-5 are the drain.
	drain := drainBuckets(buckets, base.Add(1500*time.Millisecond))
	if tps, seconds := meanTPS(drain), len(drain); tps != 400 || seconds != 3 {
		t.Errorf("drain = %.0f over %d s, want 400 over 3 (300+400+500)", tps, seconds)
	}
	// A chain that kept pace has nothing left to drain once the sender is done.
	if drain := drainBuckets(buckets, base.Add(5500*time.Millisecond)); len(drain) != 0 {
		t.Errorf("drain after the last block = %d s, want none", len(drain))
	}
}

func TestBucketTPSEmpty(t *testing.T) {
	base := time.Unix(1_700_000_000, 0)
	if got := bucketTPS(blocksAt(1, base, 3, 0)); got != nil {
		t.Errorf("a run that included nothing has no active window, got %v", got)
	}
	if got := meanTPS(nil); got != 0 {
		t.Errorf("sustained on no buckets = %v, want 0", got)
	}
}

// TestRunStatsTooShort pins the guard against runs too short to compare. Two of
// a run's active seconds are always partial, so what matters is how many whole
// seconds it sampled, not how many it touched.
func TestRunStatsTooShort(t *testing.T) {
	for _, tc := range []struct {
		active, full int
		want         bool
	}{
		{0, 0, false}, // nothing included at all: a different problem
		{5, 3, true},  // the five-second run that started this
		{7, 5, false}, // five whole seconds is the floor
		{34, 32, false},
	} {
		got := RunStats{ActiveSeconds: tc.active, FullSeconds: tc.full}.TooShort()
		if got != tc.want {
			t.Errorf("active=%d full=%d TooShort()=%v, want %v", tc.active, tc.full, got, tc.want)
		}
	}
}

// TestFullSecondTPSIgnoresPartialEdges is the regression this metric exists for.
// A run's first and last active seconds are partial — the load starts and ends
// mid-second — so `sustained` (total / active seconds) moves with where the load
// happened to fall against the second boundary. Two runs of the same binary
// differed 14% on sustained while their whole-second production agreed to 0.2%.
//
// Both runs below produce 60,000/s for three whole seconds and differ only in
// how much spilled into the partial edges.
func TestFullSecondTPSIgnoresPartialEdges(t *testing.T) {
	base := time.Unix(1_700_000_000, 0)
	mk := func(rates ...int) []blockPoint {
		var points []blockPoint
		for i, r := range rates {
			points = append(points, blocksAt(int64(i*10+1), base.Add(time.Duration(i)*time.Second), 1, r)...)
		}
		return points
	}
	early := bucketTPS(mk(50000, 60000, 60000, 60000, 10000)) // load landed early in the first second
	late := bucketTPS(mk(10000, 60000, 60000, 60000, 50000))  // and late in the last

	if got := fullSecondTPS(early); got != 60000 {
		t.Errorf("early-aligned full-second rate = %.0f, want 60000", got)
	}
	if got := fullSecondTPS(late); got != 60000 {
		t.Errorf("late-aligned full-second rate = %.0f, want 60000", got)
	}
	// Same production, but sustained cannot tell the two apart from a real change.
	if meanTPS(early) != meanTPS(late) {
		t.Fatalf("fixture broken: %v vs %v", meanTPS(early), meanTPS(late))
	}
	// A run with no interior second has no comparable rate at all.
	if got := fullSecondTPS(bucketTPS(mk(1000, 2000))); got != 0 {
		t.Errorf("two active seconds have no whole second, got %.0f", got)
	}
}

// TestUndersaturatedFlagsSenderBoundRuns pins the check against the runs that
// motivated it. Whole-seconds is not enough: evmd at a 100k load spanned 11 of
// them yet only ever queued 13% of the load, and measured 7,921 tx/s — against
// 11,426 at a 200k load that backed up to 38%.
func TestUndersaturatedFlagsSenderBoundRuns(t *testing.T) {
	for _, tc := range []struct {
		name       string
		sent       int
		maxPending int64
		want       bool
	}{
		{"evmd 200k, backed up to 38%", 200000, 76466, false},
		{"evmd 100k, only 13%", 100000, 13207, true},
		{"tempo 500k, tracked the sender", 500000, 31581, true},
		{"allegro 500k, at the sender's ceiling", 500000, 8360, true},
		{"nothing sent", 0, 0, false},
	} {
		got := BroadcastStats{Sent: tc.sent, MaxPending: tc.maxPending}.Undersaturated()
		if got != tc.want {
			t.Errorf("%s: Undersaturated() = %v, want %v", tc.name, got, tc.want)
		}
	}

	// A pool capped far below the load never holds a quarter of it; having
	// filled up is what shows the chain was behind.
	capped := BroadcastStats{Sent: 4_000_000, MaxPending: 524_288, Throttled: 1}
	if capped.Undersaturated() {
		t.Error("a run whose pool filled up was reported as keeping pace with the sender")
	}
}
