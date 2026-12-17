package v1

import (
	"fmt"
	"slices"
	"strings"
)

// self, promise and each name things in CEL expressions; global is kept for later use.
var reservedStepIDs = []string{"self", "promise", "each", "global"}

// ValidateSteps refuses steps whose needs can't be followed.
func ValidateSteps(steps []Step) error {
	ids := map[string]bool{}
	for _, step := range steps {
		if slices.Contains(reservedStepIDs, step.ID) {
			return fmt.Errorf("step %q has a reserved id; self, promise, each and global are reserved", step.ID)
		}
		if ids[step.ID] {
			return fmt.Errorf("more than one step has the id %q", step.ID)
		}
		ids[step.ID] = true
	}
	for _, step := range steps {
		for _, needed := range step.Needs {
			if !ids[needed] {
				return fmt.Errorf("step %q needs %q, which is not a step here", step.ID, needed)
			}
		}
	}
	if loop := findLoop(steps); loop != nil {
		return fmt.Errorf("steps need each other in a loop: %s", strings.Join(loop, " -> "))
	}
	return nil
}

func findLoop(steps []Step) []string {
	needs := map[string][]string{}
	for _, step := range steps {
		needs[step.ID] = step.Needs
	}

	const (
		unvisited = iota
		onPath
		done
	)
	state := map[string]int{}
	var path []string
	var visit func(id string) []string
	visit = func(id string) []string {
		state[id] = onPath
		path = append(path, id)
		for _, needed := range needs[id] {
			switch state[needed] {
			case onPath:
				start := slices.Index(path, needed)
				return append(slices.Clone(path[start:]), needed)
			case unvisited:
				if loop := visit(needed); loop != nil {
					return loop
				}
			}
		}
		path = path[:len(path)-1]
		state[id] = done
		return nil
	}

	for _, step := range steps {
		if state[step.ID] == unvisited {
			if loop := visit(step.ID); loop != nil {
				return loop
			}
		}
	}
	return nil
}

// ConfigureOrder lists steps so that each comes after the steps it needs, keeping the written
// order where needs allow. Needs that can't be followed, a missing step or a loop, are ignored
// for the steps involved.
func ConfigureOrder(steps []Step) []Step {
	return order(steps, func(step, other Step) bool { return slices.Contains(step.Needs, other.ID) })
}

// DeleteOrder lists steps so that each comes before the steps it needs: the order they are
// deleted in.
func DeleteOrder(steps []Step) []Step {
	return order(steps, func(step, other Step) bool { return slices.Contains(other.Needs, step.ID) })
}

// order takes, each time, the first remaining step that no other remaining step holds back.
func order(steps []Step, heldBackBy func(step, other Step) bool) []Step {
	remaining := slices.Clone(steps)
	ordered := make([]Step, 0, len(steps))
	for len(remaining) > 0 {
		next := slices.IndexFunc(remaining, func(step Step) bool {
			return !slices.ContainsFunc(remaining, func(other Step) bool {
				return other.ID != step.ID && heldBackBy(step, other)
			})
		})
		if next == -1 {
			next = 0
		}
		ordered = append(ordered, remaining[next])
		remaining = slices.Delete(remaining, next, next+1)
	}
	return ordered
}
