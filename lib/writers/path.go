package writers

import (
	"path/filepath"
	"strings"
)

// pathWithinDir reports whether filePath, resolved relative to baseDir, stays
// inside baseDir. It returns the cleaned, joined path and true when contained.
//
// It rejects `..` segments that escape baseDir, and paths that resolve to a
// sibling whose name merely shares baseDir's prefix (a plain string-prefix
// check would treat "/clone" as a prefix of "/clone-evil"; filepath.Rel does
// not). A contained path is never silently cleaned into a different location:
// callers reject the workload rather than relocate it.
func pathWithinDir(baseDir, filePath string) (string, bool) {
	joined := filepath.Join(baseDir, filePath)

	rel, err := filepath.Rel(baseDir, joined)
	if err != nil {
		return "", false
	}
	if rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", false
	}

	return joined, true
}

// PathWithinDir reports whether filePath, resolved relative to baseDir, stays
// inside baseDir, returning the cleaned joined path. It is the exported form of
// pathWithinDir so controllers can apply the same containment before delivery.
func PathWithinDir(baseDir, filePath string) (string, bool) {
	return pathWithinDir(baseDir, filePath)
}

// HasGitSegment reports whether filePath has a ".git" path segment. A repository
// clone's own .git directory is never a valid location for a workload, so such a
// path is refused regardless of where it resolves.
func HasGitSegment(filePath string) bool {
	for _, segment := range strings.Split(filepath.ToSlash(filepath.Clean(filePath)), "/") {
		if segment == ".git" {
			return true
		}
	}
	return false
}
