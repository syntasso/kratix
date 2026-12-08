package dryrun

import (
	"fmt"
	"sort"
	"strings"
)

const (
	summaryHeader         = "# Kratix Dry Run Summary\n\n"
	sectionSeparator      = "\n---\n\n"
	pipelineHeading       = "## Pipeline: "
	nestedPipelineHeading = "### Pipeline: "
)

// Section is one pipeline's part of a summary.
type Section struct {
	Pipeline string
	Content  string
}

// Component is one component request's part of a compound request's summary.
type Component struct {
	Promise string
	Request string
	Body    string
}

// Summary renders the summary of a plain dry run, one section per pipeline, sorted by
// pipeline name.
func Summary(sections []Section) string {
	var sb strings.Builder
	sb.WriteString(summaryHeader)
	for i, s := range sortedSections(sections) {
		if i > 0 {
			sb.WriteString(sectionSeparator)
		}
		fmt.Fprintf(&sb, pipelineHeading+"`%s`\n\n%s", s.Pipeline, s.Content)
	}
	return sb.String()
}

// CompoundSummary renders the summary of a compound request: its own pipeline sections
// nested under a compound heading, then one section per component, in the order given.
func CompoundSummary(promise, request string, sections []Section, components []Component) string {
	var sb strings.Builder
	sb.WriteString(summaryHeader)
	fmt.Fprintf(&sb, "## Compound request: `%s` / `%s`\n\n", promise, request)
	for _, s := range sortedSections(sections) {
		fmt.Fprintf(&sb, nestedPipelineHeading+"`%s`\n\n%s\n", s.Pipeline, s.Content)
	}
	for _, c := range components {
		sb.WriteString(sectionSeparator)
		fmt.Fprintf(&sb, "## Component request: `%s` / `%s`\n\n%s", c.Promise, c.Request, c.Body)
	}
	return sb.String()
}

// ComponentBody turns a component's own Summary into a body for CompoundSummary, with
// its pipeline headings nested under the component heading.
func ComponentBody(summary string) string {
	body := strings.TrimPrefix(summary, summaryHeader)
	return strings.ReplaceAll(body, pipelineHeading, nestedPipelineHeading)
}

func sortedSections(sections []Section) []Section {
	sorted := append([]Section(nil), sections...)
	sort.SliceStable(sorted, func(i, j int) bool { return sorted[i].Pipeline < sorted[j].Pipeline })
	return sorted
}
