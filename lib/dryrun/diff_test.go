package dryrun_test

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/syntasso/kratix/api/v1alpha1"
	"github.com/syntasso/kratix/lib/compression"
	"github.com/syntasso/kratix/lib/dryrun"
)

var _ = Describe("ExtractWorkFiles", func() {
	compressed := func(content string) string {
		out, err := compression.CompressContent([]byte(content))
		Expect(err).NotTo(HaveOccurred())
		return string(out)
	}

	It("returns no files for a nil Work", func() {
		Expect(dryrun.ExtractWorkFiles(nil)).To(BeEmpty())
	})

	It("returns every workload's decompressed content, keyed by file path", func() {
		work := &v1alpha1.Work{Spec: v1alpha1.WorkSpec{WorkloadGroups: []v1alpha1.WorkloadGroup{
			{Workloads: []v1alpha1.Workload{{Filepath: "a.yaml", Content: compressed("a: 1\n")}}},
			{Workloads: []v1alpha1.Workload{{Filepath: "b.yaml", Content: compressed("b: 2\n")}}},
		}}}
		Expect(dryrun.ExtractWorkFiles(work)).To(Equal(map[string]string{
			"a.yaml": "a: 1\n",
			"b.yaml": "b: 2\n",
		}))
	})

	It("errors when a workload can't be decompressed", func() {
		work := &v1alpha1.Work{Spec: v1alpha1.WorkSpec{WorkloadGroups: []v1alpha1.WorkloadGroup{
			{Workloads: []v1alpha1.Workload{{Filepath: "bad.yaml", Content: "not compressed"}}},
		}}}
		_, err := dryrun.ExtractWorkFiles(work)
		Expect(err).To(MatchError(ContainSubstring("decompressing bad.yaml")))
	})
})

var _ = Describe("DecodeYAMLDocs", func() {
	It("decodes each object, skipping empty documents", func() {
		docs, err := dryrun.DecodeYAMLDocs(`---
apiVersion: v1
kind: ConfigMap
metadata:
  name: one
---
---
apiVersion: v1
kind: Secret
metadata:
  name: two
`)
		Expect(err).NotTo(HaveOccurred())
		Expect(docs).To(HaveLen(2))
		Expect(docs[0].GetKind()).To(Equal("ConfigMap"))
		Expect(docs[0].GetName()).To(Equal("one"))
		Expect(docs[1].GetKind()).To(Equal("Secret"))
		Expect(docs[1].GetName()).To(Equal("two"))
	})

	It("errors on a document without a kind", func() {
		_, err := dryrun.DecodeYAMLDocs("foo: bar\n")
		Expect(err).To(HaveOccurred())
	})

	It("errors on content that isn't YAML", func() {
		_, err := dryrun.DecodeYAMLDocs("key: [unclosed")
		Expect(err).To(HaveOccurred())
	})
})

var _ = Describe("RenderDiff", func() {
	It("reports no changes when the files match", func() {
		files := map[string]string{"a.yaml": "a: 1\n"}
		Expect(dryrun.RenderDiff(files, files)).To(Equal(
			"**0 added · 0 modified · 0 removed**\n\nNo changes.\n"))
	})

	It("lists added, modified and removed files, in that order", func() {
		prev := map[string]string{
			"kept.yaml":    "same\n",
			"changed.yaml": "a: 1\nb: 2\n",
			"gone.yaml":    "old: true\n",
		}
		next := map[string]string{
			"kept.yaml":    "same\n",
			"changed.yaml": "a: 1\nb: 3\n",
			"new.yaml":     "new: true\n",
		}
		Expect(dryrun.RenderDiff(prev, next)).To(Equal("**1 added · 1 modified · 1 removed**\n" +
			"\n---\n\n## ➕ Added: `new.yaml`\n\n```yaml\nnew: true\n```\n" +
			"\n---\n\n## ✏️ Modified: `changed.yaml`\n\n```diff\n" +
			"--- a/changed.yaml\n+++ b/changed.yaml\n a: 1\n-b: 2\n+b: 3\n```\n" +
			"\n---\n\n## 🗑️ Removed: `gone.yaml`\n\n```yaml\nold: true\n```\n"))
	})

	It("marks each changed line, keeps unchanged lines as context, and copes with a missing final newline", func() {
		prev := map[string]string{"app.yaml": "a: 1\nb: 2\nc: 3\nd: 4"}
		next := map[string]string{"app.yaml": "a: 1\nc: 3\nd: 5\ne: 6\n"}
		Expect(dryrun.RenderDiff(prev, next)).To(Equal("**0 added · 1 modified · 0 removed**\n" +
			"\n---\n\n## ✏️ Modified: `app.yaml`\n\n```diff\n" +
			"--- a/app.yaml\n+++ b/app.yaml\n" +
			" a: 1\n" +
			"-b: 2\n" +
			" c: 3\n" +
			"-d: 4\n" +
			"+d: 5\n" +
			"+e: 6\n" +
			"```\n"))
	})

	It("sorts the files within each group by path", func() {
		next := map[string]string{"b.yaml": "b\n", "a.yaml": "a\n"}
		Expect(dryrun.RenderDiff(nil, next)).To(Equal("**2 added · 0 modified · 0 removed**\n" +
			"\n---\n\n## ➕ Added: `a.yaml`\n\n```yaml\na\n```\n" +
			"\n---\n\n## ➕ Added: `b.yaml`\n\n```yaml\nb\n```\n"))
	})
})
