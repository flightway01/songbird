package report

import (
	"math"
)

// Histogram counts milliseconds in fixed log-spaced buckets, so memory is
// the same whatever the number of requests. Each bucket spans a factor of
// bucketRatio, and a percentile is reported as its bucket's geometric
// middle, so it is within about ±2% of the true value (and exact below
// 1 ms). Values past maxMS land in the last bucket.
type Histogram struct {
	Counts [numBuckets]int64
	N      int64
}

const (
	bucketRatio = 1.04
	maxMS       = 24 * 60 * 60 * 1000 // one day
)

// PercentileError is the relative error of a reported percentile, as
// printed on the report.
const PercentileError = "±2%"

var (
	logRatio = math.Log(bucketRatio)
)

// numBuckets covers 1 ms to maxMS: ln(86 400 000) / ln(1.04) is about 465,
// plus a bucket below 1 ms and one for anything past the end.
const numBuckets = 468

func bucketOf(ms int64) int {
	if ms < 1 {
		return 0
	}
	b := int(math.Log(float64(ms))/logRatio) + 1
	return min(b, numBuckets-1)
}

// Add counts one value.
func (h *Histogram) Add(ms int64) {
	h.Counts[bucketOf(ms)]++
	h.N++
}

// Percentile returns the value at p (0 to 1), or -1 with no values.
func (h *Histogram) Percentile(p float64) float64 {
	if h.N == 0 {
		return -1
	}
	rank := int64(math.Ceil(p * float64(h.N)))
	rank = max(rank, 1)
	var seen int64
	for b, c := range h.Counts {
		seen += c
		if seen >= rank {
			if b == 0 {
				return 0
			}
			lo := math.Pow(bucketRatio, float64(b-1))
			return lo * math.Sqrt(bucketRatio) // the bucket's geometric middle
		}
	}
	return maxMS
}
