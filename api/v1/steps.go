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
	loop := findLoopInNeeds(steps)
	if len(loop) > 0 {
		return fmt.Errorf("steps need each other in a loop: %s", strings.Join(loop, " -> "))
	}
	return nil
}

func findLoopInNeeds(steps []Step) []string {
	needsByStepID := map[string][]string{}
	for _, step := range steps {
		needsByStepID[step.ID] = step.Needs
	}
	loopFreeStepIDs := map[string]bool{}
	for _, step := range steps {
		loop := followNeeds(step.ID, needsByStepID, []string{}, loopFreeStepIDs)
		if len(loop) > 0 {
			return loop
		}
	}
	return nil
}

func followNeeds(
	stepID string, needsByStepID map[string][]string, path []string, loopFreeStepIDs map[string]bool,
) []string {
	loopStart := slices.Index(path, stepID)
	if loopStart != -1 {
		return append(slices.Clone(path[loopStart:]), stepID)
	}
	if loopFreeStepIDs[stepID] {
		return nil
	}
	path = append(path, stepID)
	for _, neededID := range needsByStepID[stepID] {
		loop := followNeeds(neededID, needsByStepID, path, loopFreeStepIDs)
		if len(loop) > 0 {
			return loop
		}
	}
	loopFreeStepIDs[stepID] = true
	return nil
}
