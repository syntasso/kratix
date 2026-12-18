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
	_, err := ConfigureOrder(steps)
	return err
}

// ConfigureOrder lists steps so that each comes after the steps it needs, keeping the written
// order where needs allow. Needs on a missing step are ignored. Steps that need each other in a
// loop are still listed, in written order, alongside an error naming the loop.
func ConfigureOrder(steps []Step) ([]Step, error) {
	ordered, stuck := order(steps, func(step, other Step) bool { return slices.Contains(step.Needs, other.ID) })
	if stuck == nil {
		return ordered, nil
	}
	return ordered, fmt.Errorf("steps need each other in a loop: %s", strings.Join(loopIn(stuck), " -> "))
}

// DeleteOrder lists steps so that each comes before the steps it needs: the order they are
// deleted in.
func DeleteOrder(steps []Step) []Step {
	ordered, _ := order(steps, func(step, other Step) bool { return slices.Contains(other.Needs, step.ID) })
	return ordered
}

// order takes, each time, the first remaining step that no other remaining step holds back. When
// every remaining step is held back, they need each other in a loop: it returns them as stuck and
// takes the first anyway.
func order(steps []Step, heldBackBy func(step, other Step) bool) (ordered, stuck []Step) {
	remaining := slices.Clone(steps)
	ordered = make([]Step, 0, len(steps))
	for len(remaining) > 0 {
		next := slices.IndexFunc(remaining, func(step Step) bool {
			return !slices.ContainsFunc(remaining, func(other Step) bool { return heldBackBy(step, other) })
		})
		if next == -1 {
			if stuck == nil {
				stuck = slices.Clone(remaining)
			}
			next = 0
		}
		ordered = append(ordered, remaining[next])
		remaining = slices.Delete(remaining, next, next+1)
	}
	return ordered, stuck
}

// loopIn follows needs among stuck steps, each of which needs another of them, until a step
// repeats.
func loopIn(stuck []Step) []string {
	path := []string{stuck[0].ID}
	for {
		step := stuck[slices.IndexFunc(stuck, func(s Step) bool { return s.ID == path[len(path)-1] })]
		next := step.Needs[slices.IndexFunc(step.Needs, func(id string) bool {
			return slices.ContainsFunc(stuck, func(s Step) bool { return s.ID == id })
		})]
		if start := slices.Index(path, next); start != -1 {
			return append(path[start:], next)
		}
		path = append(path, next)
	}
}
