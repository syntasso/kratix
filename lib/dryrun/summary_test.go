package dryrun_test

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/syntasso/kratix/lib/dryrun"
)

var _ = Describe("Summary", func() {
	It("writes one section per pipeline, sorted by pipeline name", func() {
		summary := dryrun.Summary([]dryrun.Section{
			{Pipeline: "second", Content: "two\n"},
			{Pipeline: "first", Content: "one\n"},
		})
		Expect(summary).To(Equal("# Kratix Dry Run Summary\n\n" +
			"## Pipeline: `first`\n\none\n" +
			"\n---\n\n" +
			"## Pipeline: `second`\n\ntwo\n"))
	})

	It("writes only the header when there are no sections", func() {
		Expect(dryrun.Summary(nil)).To(Equal("# Kratix Dry Run Summary\n\n"))
	})
})

var _ = Describe("CompoundSummary", func() {
	It("nests the pipeline sections under the compound heading and follows them with each component", func() {
		summary := dryrun.CompoundSummary("app", "my-app",
			[]dryrun.Section{
				{Pipeline: "second", Content: "two\n"},
				{Pipeline: "first", Content: "one\n"},
			},
			[]dryrun.Component{
				{Promise: "redis", Request: "cache", Body: "cache body\n"},
				{Promise: "postgres", Request: "db", Body: "db body\n"},
			})
		Expect(summary).To(Equal("# Kratix Dry Run Summary\n\n" +
			"## Compound request: `app` / `my-app`\n\n" +
			"### Pipeline: `first`\n\none\n\n" +
			"### Pipeline: `second`\n\ntwo\n\n" +
			"\n---\n\n## Component request: `redis` / `cache`\n\ncache body\n" +
			"\n---\n\n## Component request: `postgres` / `db`\n\ndb body\n"))
	})
})

var _ = Describe("ComponentBody", func() {
	It("drops the header and nests the pipeline headings a level deeper", func() {
		summary := dryrun.Summary([]dryrun.Section{
			{Pipeline: "a", Content: "one\n"},
			{Pipeline: "b", Content: "two\n"},
		})
		Expect(dryrun.ComponentBody(summary)).To(Equal(
			"### Pipeline: `a`\n\none\n\n---\n\n### Pipeline: `b`\n\ntwo\n"))
	})
})
