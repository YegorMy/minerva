package heap

// The C8 reference uses the RB configuration objective and two Leiden
// iterations (Traag, Waltman and van Eck, doi:10.1038/s41598-019-41695-z).
// Vertex order, random-neighbour refinement and contraction multiplicities
// matter when comparing seeded membership across implementations.

import (
	"context"
	"math"
	"slices"

	"gonum.org/v1/gonum/mathext/prng"
)

// Vertices are ordered as in the frozen input. After contraction size counts
// the original vertices, while strength includes both ends of each self-loop.
type arc struct {
	to     int
	weight float64
}
type network struct {
	edges    []Edge
	adj      [][]arc
	strength []float64
	size     []int
	total    float64
}

func newNetwork(edges []Edge, size []int) *network {
	g := &network{edges: edges, size: size, adj: make([][]arc, len(size)), strength: make([]float64, len(size))}
	for _, e := range edges {
		g.adj[e.From] = append(g.adj[e.From], arc{e.To, e.Weight})
		g.adj[e.To] = append(g.adj[e.To], arc{e.From, e.Weight})
		g.strength[e.From] += e.Weight
		g.strength[e.To] += e.Weight
		g.total += 2 * e.Weight
	}
	for _, a := range g.adj {
		slices.SortFunc(a, func(x, y arc) int { return x.to - y.to })
	}
	return g
}

func integers(n int) []int {
	ids := make([]int, n)
	for i := range ids {
		ids[i] = i
	}
	return ids
}

func draw(r *prng.MT19937, n int) int {
	if n <= 1 {
		return 0
	}
	width := uint32(n)
	threshold := (-width) % width
	for {
		v := uint64(r.Uint32()) * uint64(width)
		if uint32(v) >= threshold {
			return int(v >> 32)
		}
	}
}

func shuffled(r *prng.MT19937, n int) []int {
	ids := integers(n)
	for i := n - 1; i > 0; i-- {
		j := draw(r, i+1)
		ids[i], ids[j] = ids[j], ids[i]
	}
	return ids
}

// Compact by original size, then by number of coarse vertices. Stable labels
// also fix the vertex visit order of the next seeded level.
func renumber(labels, size []int) int {
	type count struct{ mass, vertices, id int }
	rank := make([]count, len(size))
	for i, c := range labels {
		rank[c].id = c
		rank[c].mass += size[i]
		rank[c].vertices++
	}
	slices.SortFunc(rank, func(a, b count) int {
		if a.mass != b.mass {
			return b.mass - a.mass
		}
		if a.vertices != b.vertices {
			return b.vertices - a.vertices
		}
		return a.id - b.id
	})
	mapping := make([]int, len(rank))
	k := 0
	for _, entry := range rank {
		if entry.vertices == 0 {
			break
		}
		mapping[entry.id] = k
		k++
	}
	for i, c := range labels {
		labels[i] = mapping[c]
	}
	return k
}

func (g *network) contract(labels []int, k int, keepLoops bool) *network {
	weights := make(map[[2]int]float64)
	for _, e := range g.edges {
		a, b := labels[e.From], labels[e.To]
		if a == b && !keepLoops {
			continue
		}
		// In a Leiden refinement, crossing edges leaving either child
		// group remain separate parallel edges. The random-neighbour
		// refinement samples edge multiplicity on the next coarse graph.
		key := [2]int{a, b}
		if !keepLoops {
			key = [2]int{min(a, b), max(a, b)}
		}
		weights[key] += e.Weight
	}
	next := make([]Edge, 0, len(weights))
	for ab, w := range weights {
		next = append(next, Edge{ab[0], ab[1], w})
	}
	sortEdges(next)
	for i, e := range next {
		if e.To < e.From {
			next[i].From, next[i].To = e.To, e.From
		}
	}
	size := make([]int, k)
	for i, c := range labels {
		size[c] += g.size[i]
	}
	return newNetwork(next, size)
}

type partition struct {
	labels, count []int
	strength      []float64
}

func (g *network) partition(labels []int) partition {
	p := partition{labels: labels, count: make([]int, len(labels)), strength: make([]float64, len(labels))}
	for i, c := range labels {
		p.count[c]++
		p.strength[c] += g.strength[i]
	}
	return p
}
func (p partition) move(i, target int, weight float64) {
	old := p.labels[i]
	p.count[old]--
	p.count[target]++
	p.strength[old] -= weight
	p.strength[target] += weight
	p.labels[i] = target
}

// Queue local moves maximise the RB configuration objective. A vertex whose
// neighbour moves may become profitable again.
func (g *network) move(ctx context.Context, r *prng.MT19937, gamma float64, p partition) error {
	n := len(p.labels)
	q := shuffled(r, n)
	queued := make([]bool, n)
	empty := make([]int, 0, n)
	for c := n - 1; c >= 0; c-- {
		queued[c] = true
		if p.count[c] == 0 {
			empty = append(empty, c)
		}
	}
	weight := make([]float64, n)
	seen := make([]bool, n)
	groups := make([]int, 0)
	for head, pending := 0, n; pending > 0; {
		if err := ctx.Err(); err != nil {
			return err
		}
		u := q[head]
		head = (head + 1) % n
		pending--
		queued[u] = false
		from := p.labels[u]
		ku := g.strength[u]
		groups = groups[:0]
		for _, a := range g.adj[u] {
			if a.to == u {
				continue
			}
			c := p.labels[a.to]
			if !seen[c] {
				groups = append(groups, c)
				seen[c] = true
			}
			weight[c] += a.weight
		}
		if p.count[from] > 1 && len(empty) > 0 {
			groups = append(groups, empty[len(empty)-1])
		}
		scale := gamma * ku / g.total
		stay := weight[from] - scale*(p.strength[from]-ku)
		best, gain := from, 1.2e-15
		for _, c := range groups {
			if c == from {
				continue
			}
			change := weight[c] - scale*p.strength[c] - stay
			if change > gain {
				best, gain = c, change
			}
		}
		for _, c := range groups {
			weight[c] = 0
			seen[c] = false
		}
		if best == from {
			continue
		}
		if p.count[best] == 0 {
			empty = empty[:len(empty)-1]
		}
		p.move(u, best, ku)
		if p.count[from] == 0 {
			empty = append(empty, from)
		}
		for _, a := range g.adj[u] {
			if !queued[a.to] && p.labels[a.to] != best {
				q[(head+pending)%n] = a.to
				pending++
				queued[a.to] = true
			}
		}
	}
	return nil
}

// Refine inside each parent by attempting a singleton merge with a sampled
// neighbouring community. Keep the current vertex as a possible choice.
func (g *network) refine(ctx context.Context, r *prng.MT19937, gamma float64, parent []int) ([]int, int, error) {
	p := g.partition(integers(len(parent)))
	eligible := make([]int, 0)
	for _, u := range shuffled(r, len(parent)) {
		if err := ctx.Err(); err != nil {
			return nil, 0, err
		}
		old := p.labels[u]
		if p.count[old] != 1 {
			continue
		}
		eligible = eligible[:0]
		for _, a := range g.adj[u] {
			if parent[a.to] == parent[u] {
				eligible = append(eligible, p.labels[a.to])
			}
		}
		if len(eligible) == 0 || draw(r, len(eligible)+1) == 0 {
			continue
		}
		to := eligible[draw(r, len(eligible))]
		if to == old {
			continue
		}
		var connection float64
		for _, a := range g.adj[u] {
			if p.labels[a.to] == to {
				connection += a.weight
			}
		}
		if connection >= gamma*g.strength[u]*p.strength[to]/g.total {
			p.move(u, to, g.strength[u])
		}
	}
	return p.labels, renumber(p.labels, g.size), nil
}

func leiden(ctx context.Context, original *network, gamma float64) ([]int, int, error) {
	r := prng.NewMT19937()
	r.Seed(16)
	n := len(original.size)
	result := integers(n)
	if original.total == 0 {
		return result, n, nil
	}
	k := n
	for range 2 {
		g := original
		labels := slices.Clone(result)
		indices := integers(n)
		for {
			if err := g.move(ctx, r, gamma, g.partition(labels)); err != nil {
				return nil, 0, err
			}
			k = renumber(labels, g.size)
			for i, x := range indices {
				result[i] = labels[x]
			}
			refined, nref, err := g.refine(ctx, r, gamma, labels)
			if err != nil {
				return nil, 0, err
			}
			if nref == len(g.size) || k == len(g.size) {
				break
			}
			induced := make([]int, nref)
			for i, c := range refined {
				induced[c] = labels[i]
			}
			for i, x := range indices {
				indices[i] = refined[x]
			}
			g = g.contract(refined, nref, true)
			labels = induced
		}
		renumber(result, original.size)
	}
	return result, k, nil
}

// Search matches the C8 budget of eight RB resolutions per level.
type Level struct {
	Membership []int
	Count      int
	Resolution float64
	Trials     int
}

func nearestLevel(ctx context.Context, g *network, target, budget int) (Level, error) {
	type attempt struct{ logResolution, logCount float64 }
	history := make([]attempt, 0, 8)
	var out Level
	best := math.Inf(1)
	res := 1.
	want := math.Log(float64(target))
	for attemptIndex := 1; attemptIndex <= budget; attemptIndex++ {
		labels, k, err := leiden(ctx, g, res)
		if err != nil {
			return out, err
		}
		lk := math.Log(float64(k))
		lr := math.Log(res)
		distance := math.Abs(lk - want)
		if distance < best {
			out = Level{Membership: labels, Count: k, Resolution: res}
			best = distance
		}
		out.Trials = attemptIndex
		if distance < 0.08 {
			break
		}
		history = append(history, attempt{lr, lk})
		slices.SortStableFunc(history, func(a, b attempt) int {
			da, db := math.Abs(a.logCount-want), math.Abs(b.logCount-want)
			if da < db {
				return -1
			}
			if da > db {
				return 1
			}
			return 0
		})
		slope := 1.
		if len(history) > 1 {
			a, b := history[0], history[1]
			if math.Abs(b.logResolution-a.logResolution) > 1e-9 {
				slope = max(.2, (b.logCount-a.logCount)/(b.logResolution-a.logResolution))
			}
		}
		res = math.Exp(max(-12., min(12., lr+(want-lk)/slope)))
	}
	return out, nil
}
