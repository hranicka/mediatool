package dedup

import (
	"math"
)

// durationCompatible reports whether two durations are close enough for a
// candidate pair: a fixed 10 s floor covers small header/trailer or
// rounding differences, tolPct covers framerate variants and cut scenes.
func durationCompatible(d1, d2, tolPct float64) bool {
	maxDiff := math.Max(10, math.Max(d1, d2)*tolPct/100)
	return math.Abs(d1-d2) <= maxDiff
}

// findRoot resolves the root of x's set with path halving.
func findRoot(parent []int, x int) int {
	for parent[x] != x {
		parent[x] = parent[parent[x]]
		x = parent[x]
	}
	return x
}

// unionGroups merges matched pairs into connected components and returns
// those with at least two members, each sorted by member index.
func unionGroups(n int, pairs [][2]int) [][]int {
	parent := make([]int, n)
	for i := range parent {
		parent[i] = i
	}
	for _, p := range pairs {
		rx, ry := findRoot(parent, p[0]), findRoot(parent, p[1])
		if rx != ry {
			parent[rx] = ry
		}
	}
	comp := map[int][]int{}
	for i := 0; i < n; i++ {
		root := findRoot(parent, i)
		comp[root] = append(comp[root], i)
	}
	var out [][]int
	for _, members := range comp {
		if len(members) >= 2 {
			out = append(out, members)
		}
	}
	return out
}
