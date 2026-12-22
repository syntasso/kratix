package v1

import (
	"errors"
	"fmt"
	"slices"
	"strings"
)

// self, promise and each name things in CEL expressions; global is kept for later use.
var reservedStepIDs = []string{"self", "promise", "each", "global"}

func (s *Step) IsPipeline() bool {
	return s.Pipeline != nil
}

func (s *Step) IsManifests() bool {
	return len(s.Manifests) > 0
}

// ValidateSteps refuses steps Kratix can't run.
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
		if err := validateStepHasAPipelineOrManifests(step); err != nil {
			return err
		}
	}
	if countStepsWithDeletePipeline(steps) > 1 {
		return errors.New("at most one step can have a delete pipeline")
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

func validateStepHasAPipelineOrManifests(step Step) error {
	switch {
	case step.IsPipeline() && step.IsManifests():
		return fmt.Errorf("step %q has both a pipeline and manifests", step.ID)
	case step.IsManifests():
		return nil
	case step.IsPipeline() && (step.Pipeline.Configure != nil || step.Pipeline.Delete != nil):
		return nil
	case step.IsPipeline():
		return fmt.Errorf("step %q has a pipeline with neither configure nor delete", step.ID)
	default:
		return fmt.Errorf("step %q has neither a pipeline nor manifests", step.ID)
	}
}

func countStepsWithDeletePipeline(steps []Step) int {
	stepsWithDeletePipeline := 0
	for _, step := range steps {
		if step.IsPipeline() && step.Pipeline.Delete != nil {
			stepsWithDeletePipeline++
		}
	}
	return stepsWithDeletePipeline
}

func findLoopInNeeds(steps []Step) []string {
	needsOfStep := map[string][]string{}
	for _, step := range steps {
		needsOfStep[step.ID] = step.Needs
	}
	stepIDsCheckedWithNoLoop := map[string]bool{}
	for _, step := range steps {
		loop := findLoopByFollowingNeedsFrom(step.ID, []string{}, needsOfStep, stepIDsCheckedWithNoLoop)
		if len(loop) > 0 {
			return loop
		}
	}
	return nil
}

// Follows needs one step at a time, remembering the steps on the path so far.
// Reaching a step that is already on the path means we went round in a loop.
func findLoopByFollowingNeedsFrom(
	stepID string, stepIDsOnPath []string, needsOfStep map[string][]string, stepIDsCheckedWithNoLoop map[string]bool,
) []string {
	if slices.Contains(stepIDsOnPath, stepID) {
		return loopFromPath(stepIDsOnPath, stepID)
	}
	if stepIDsCheckedWithNoLoop[stepID] {
		return nil
	}
	stepIDsOnPath = append(stepIDsOnPath, stepID)
	for _, neededID := range needsOfStep[stepID] {
		loop := findLoopByFollowingNeedsFrom(neededID, stepIDsOnPath, needsOfStep, stepIDsCheckedWithNoLoop)
		if len(loop) > 0 {
			return loop
		}
	}
	stepIDsCheckedWithNoLoop[stepID] = true
	return nil
}

// The path may start before the loop does, so it drops the steps before the repeated one.
func loopFromPath(stepIDsOnPath []string, repeatedStepID string) []string {
	loopStart := slices.Index(stepIDsOnPath, repeatedStepID)
	return append(slices.Clone(stepIDsOnPath[loopStart:]), repeatedStepID)
}
