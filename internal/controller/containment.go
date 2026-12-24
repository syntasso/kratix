/*
Copyright 2026 Syntasso.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
*/

package controller

import (
	"fmt"
	"path/filepath"
	"strings"

	"github.com/syntasso/kratix/api/v1alpha1"
	"github.com/syntasso/kratix/internal/logging"
	"github.com/syntasso/kratix/lib/writers"
)

// ErrWorkloadOutsideDestination is returned when a workload would be written
// outside its Destination directory. A WorkPlacement's workload filepaths, and
// the identity fields its directory is derived from, are validated against the
// Destination path before anything is written.
var ErrWorkloadOutsideDestination = fmt.Errorf("workload path is outside the destination directory")

// kratixStateDir is where Kratix keeps its per-WorkPlacement state files in
// filepath mode "none". The controller manages that location, so a workload is
// not written into it directly.
const kratixStateDir = ".kratix"

// isSafePathSegment reports whether s is a single, safe path segment: non-empty,
// not "." or "..", and containing no separator. The directory a WorkPlacement
// writes to is built from the promise, resource, pipeline and group identifiers,
// so each must be a plain segment for the directory to stay where it is expected.
func isSafePathSegment(s string) bool {
	if s == "" || s == "." || s == ".." {
		return false
	}
	return !strings.ContainsAny(s, "/\\")
}

// destinationContains reports whether filePath, resolved relative to the
// Destination path, stays within it.
func destinationContains(destinationPath, filePath string) bool {
	_, ok := writers.PathWithinDir(destinationPath, filePath)
	return ok
}

// validateWorkloadContainment rejects a delivery whose workloads would be written
// outside the Destination directory, into the repository's .git directory, or (in
// mode none) into the managed .kratix state directory, and whose directory-identity
// fields are not single path segments. It runs before a create. Removal uses the
// softer filters below so a stale out-of-bounds entry cannot block cleanup.
func (w *workPlacementReconcileContext) validateWorkloadContainment(mode string) error {
	wp := w.workPlacement
	// promiseName is always part of the directory. resourceName and pipelineName
	// are empty for some Works (a Promise's dependencies, or a pipeline-less Work)
	// and filepath.Join drops an empty segment, so validate those only when set.
	if !isSafePathSegment(wp.Spec.PromiseName) {
		return fmt.Errorf("%w: promiseName %q is not a valid path segment", ErrWorkloadOutsideDestination, wp.Spec.PromiseName)
	}
	for _, field := range []struct{ name, value string }{
		{"resourceName", wp.Spec.ResourceName},
		{"pipelineName", wp.PipelineName()},
	} {
		if field.value != "" && !isSafePathSegment(field.value) {
			return fmt.Errorf("%w: %s %q is not a valid path segment", ErrWorkloadOutsideDestination, field.name, field.value)
		}
	}
	// The group ID's first characters become a directory segment (shortID); a
	// separator in it would change the directory, so reject one anywhere in the ID.
	if strings.ContainsAny(wp.Spec.ID, "/\\") {
		return fmt.Errorf("%w: workloadGroupID %q is not a valid path segment", ErrWorkloadOutsideDestination, wp.Spec.ID)
	}

	base := w.destination.Spec.Path
	for _, workload := range wp.Spec.Workloads {
		if !destinationContains(base, workload.Filepath) {
			return fmt.Errorf("%w: %q escapes %q", ErrWorkloadOutsideDestination, workload.Filepath, base)
		}
		if writers.HasGitSegment(workload.Filepath) {
			return fmt.Errorf("%w: %q is within a .git directory", ErrWorkloadOutsideDestination, workload.Filepath)
		}
		if mode == v1alpha1.FilepathModeNone && hasLeadingSegment(workload.Filepath, kratixStateDir) {
			return fmt.Errorf("%w: %q is within the managed %s directory", ErrWorkloadOutsideDestination, workload.Filepath, kratixStateDir)
		}
	}
	return nil
}

// hasLeadingSegment reports whether the cleaned path's first segment is segment.
func hasLeadingSegment(filePath, segment string) bool {
	clean := filepath.ToSlash(filepath.Clean(filePath))
	first, _, _ := strings.Cut(clean, "/")
	return first == segment
}

// containedPaths drops and logs any path that resolves outside the Destination
// directory, so a stray entry (e.g. from an older state file) is skipped rather
// than deleted and cannot block cleanup. The paths are already prefixed with the
// Destination path, so pathUnderDir does a Rel check, not a Join.
func (w *workPlacementReconcileContext) containedPaths(paths []string) []string {
	base := w.destination.Spec.Path
	var kept []string
	dropped := false
	for _, p := range paths {
		if pathUnderDir(base, p) && !writers.HasGitSegment(p) {
			kept = append(kept, p)
			continue
		}
		dropped = true
		logging.Warn(w.logger, "skipping removal of a path outside the destination directory",
			"filepath", p, "destinationPath", base)
	}
	// Return the input untouched when nothing is dropped, so a nil list stays nil.
	if !dropped {
		return paths
	}
	return kept
}

// pathUnderDir reports whether path (relative to the state store root) stays within
// base (also relative to the state store root).
func pathUnderDir(base, path string) bool {
	rel, err := filepath.Rel(filepath.Clean(base), filepath.Clean(path))
	if err != nil {
		return false
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}
