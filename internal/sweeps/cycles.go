package sweeps

import (
	"context"
	"crypto/sha256"
	"fmt"
	"slices"
	"strings"
)

const maxCycleGroupsPerRound = 10

// Tarjan's search visits each vertex and edge once. Report strongly connected groups, not
// every simple cycle: dense groups can have exponentially many paths. Sorting stabilizes
// the recipient and example; the identity depends only on the sorted group members.
func cycleDecisions(ctx context.Context, issues []issue) ([]decision, error) {
	graph := map[string][]string{}
	refs := map[string]issueRef{}
	var starts []string
	for _, is := range issues {
		key := is.ref.String()
		refs[key] = is.ref
		starts = append(starts, key)
	}
	for _, is := range issues {
		for _, b := range is.blockers {
			key := b.ref.String()
			if _, open := refs[key]; open && !b.closed {
				graph[is.ref.String()] = append(graph[is.ref.String()], key)
			}
		}
		slices.Sort(graph[is.ref.String()])
	}
	slices.Sort(starts)
	index, low := map[string]int{}, map[string]int{}
	onStack := map[string]bool{}
	var stack []string
	var groups [][]string
	nextIndex := 0
	var visit func(string) error
	visit = func(node string) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		nextIndex++
		index[node], low[node] = nextIndex, nextIndex
		stack = append(stack, node)
		onStack[node] = true
		for _, next := range graph[node] {
			if index[next] == 0 {
				if err := visit(next); err != nil {
					return err
				}
				low[node] = min(low[node], low[next])
			} else if onStack[next] {
				low[node] = min(low[node], index[next])
			}
		}
		if low[node] == index[node] {
			var group []string
			for {
				last := stack[len(stack)-1]
				stack = stack[:len(stack)-1]
				onStack[last] = false
				group = append(group, last)
				if last == node {
					break
				}
			}
			if len(group) > 1 || slices.Contains(graph[node], node) {
				slices.Sort(group)
				groups = append(groups, group)
			}
		}
		return nil
	}
	for _, start := range starts {
		if index[start] == 0 {
			if err := visit(start); err != nil {
				return nil, err
			}
		}
	}
	slices.SortFunc(groups, func(a, b []string) int { return strings.Compare(a[0], b[0]) })
	var decisions []decision
	for _, group := range groups {
		path, err := exampleCycle(ctx, graph, group)
		if err != nil {
			return nil, err
		}
		sum := sha256.Sum256([]byte(strings.Join(group, "\n")))
		decisions = append(decisions, decision{
			cycle: true, cause: fmt.Sprintf("sweep:cycle:%x", sum), ref: refs[group[0]],
			comment: "Dependency cycle group (Blocked by): " + strings.Join(group, ", ") +
				". Example cycle: " + strings.Join(path, " → ") +
				". This group is reported once. Remove Blocked by links or text references to break its cycles.",
		})
	}
	return decisions, nil
}

// Within a strongly connected group a path back to start exists. Visit each member at most
// once, stopping at the first such path; this is not a simple-cycle enumeration.
func exampleCycle(ctx context.Context, graph map[string][]string, group []string) ([]string, error) {
	members := map[string]bool{}
	for _, member := range group {
		members[member] = true
	}
	seen := map[string]bool{}
	start := group[0]
	var path []string
	var visit func(string) (bool, error)
	visit = func(node string) (bool, error) {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		seen[node] = true
		path = append(path, node)
		for _, next := range graph[node] {
			if !members[next] {
				continue
			}
			if next == start {
				path = append(path, start)
				return true, nil
			}
			if !seen[next] {
				found, err := visit(next)
				if found || err != nil {
					return found, err
				}
			}
		}
		path = path[:len(path)-1]
		return false, nil
	}
	_, err := visit(start)
	return path, err
}
