package expressions_test

import (
	"errors"
	"fmt"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/syntasso/kratix/lib/expressions"
)

var _ = Describe("Rendering a manifest", func() {
	var (
		selfType *expressions.SelfType
		self     map[string]any
	)

	BeforeEach(func() {
		selfType = newSelfType(true)
		self = map[string]any{
			"metadata": map[string]any{"name": "shop", "namespace": "team-a"},
			"spec": map[string]any{
				"size":     int64(5),
				"ratio":    int64(2),
				"my-field": "dashed",
				"limit":    "50%",
				"ports":    []any{map[string]any{"number": int64(80)}, map[string]any{"number": int64(443)}},
				"values":   map[string]any{"replicas": int64(3)},
			},
		}
	})

	DescribeTable("fills a value", func(value string, expected any) {
		rendered, err := selfType.NewRenderer(self).Render(map[string]any{"value": value})

		Expect(err).NotTo(HaveOccurred())
		Expect(rendered).To(Equal(map[string]any{"value": expected}))
	},
		Entry("keeping an integer", "${self.spec.size}", int64(5)),
		Entry("making text with string()", "${string(self.spec.size)}", "5"),
		Entry("making an integer text inside a longer text", "size-${self.spec.size}", "size-5"),
		Entry("making a boolean text inside a longer text", "on=${self.spec.size > 3}", "on=true"),
		Entry("joining several expressions", "${self.metadata.namespace}/${self.metadata.name}", "team-a/shop"),
		Entry("keeping an object", "${self.spec.values}", map[string]any{"replicas": int64(3)}),
		Entry("reading free-form values", "${self.spec.values.replicas}", int64(3)),
		Entry("reading a field with a dash", "${self.spec.`my-field`}", "dashed"),
		Entry("reading a field that can be a number or text", "${self.spec.limit}", "50%"),
		Entry("building a list", "${self.spec.ports.map(p, p.number)}", []any{int64(80), int64(443)}),
		Entry("building an object", "${{'size': self.spec.size}}", map[string]any{"size": int64(5)}),
		Entry("reading a whole number as a number", "${self.spec.ratio * 2.5}", float64(5)),
		Entry("keeping null", "${null}", nil),
		Entry("falling back when there is no status", "${has(self.status.host) ? self.status.host : 'none'}", "none"),
		Entry("falling back when there are no labels", "${'team' in self.metadata.labels ? 'a' : 'none'}", "none"),
		Entry("unescaping a literal", "$${HOME}", "${HOME}"),
		Entry("leaving text alone", "blue", "blue"),
		Entry("leaving empty text alone", "", ""),
	)

	It("fills values at any depth, and keeps everything else", func() {
		rendered, err := selfType.NewRenderer(self).Render(map[string]any{
			"kind": "ConfigMap",
			"data": map[string]any{"$${KEY}": []any{map[string]any{"name": "${self.metadata.name}"}, int64(1), true, nil}},
		})

		Expect(err).NotTo(HaveOccurred())
		Expect(rendered).To(Equal(map[string]any{
			"kind": "ConfigMap",
			"data": map[string]any{"${KEY}": []any{map[string]any{"name": "shop"}, int64(1), true, nil}},
		}))
	})

	DescribeTable("loops over a map in the order of its keys, every time", func(expression string, expected any) {
		env := map[string]any{"d": "4", "b": "2", "a": "1", "e": "5", "c": "3"}
		self["spec"].(map[string]any)["values"] = map[string]any{"env": env, "list": []any{env}}

		for range 50 {
			rendered, err := selfType.NewRenderer(self).Render(map[string]any{"value": "${" + expression + "}"})
			Expect(err).NotTo(HaveOccurred())
			Expect(rendered).To(Equal(map[string]any{"value": expected}))
		}
	},
		Entry("read from the object", "self.spec.values.env.map(k, k + self.spec.values.env[k]).join(',')", "a1,b2,c3,d4,e5"),
		Entry("inside a list", "self.spec.values.list.map(m, m.map(k, k).join(''))", []any{"abcde"}),
		Entry("written in the expression", "{'c': 1, 'a': 2, 'b': 3}.map(k, k)", []any{"a", "b", "c"}),
		Entry("with whole numbers as keys", "{10: 'a', 9: 'b', 11: 'c'}.map(k, k)", []any{int64(9), int64(10), int64(11)}),
		Entry("with two variables", "self.spec.values.env.transformList(k, v, k + v).join(',')", "a1,b2,c3,d4,e5"),
		Entry("after filtering", "self.spec.values.env.filter(k, k != 'c').join('')", "abde"),
	)

	It("doesn't change the object it reads", func() {
		_, err := selfType.NewRenderer(self).Render(map[string]any{"value": "${self.spec.ratio}"})

		Expect(err).NotTo(HaveOccurred())
		Expect(self).NotTo(HaveKey("status"))
		Expect(self["spec"]).To(HaveKeyWithValue("ratio", int64(2)))
	})

	It("reads a whole number as a number in a declared status field", func() {
		self["status"] = map[string]any{"load": int64(2)}

		rendered, err := selfType.NewRenderer(self).Render(map[string]any{"value": "${self.status.load * 1.5}"})

		Expect(err).NotTo(HaveOccurred())
		Expect(rendered).To(Equal(map[string]any{"value": float64(3)}))
	})

	It("fails rather than waits when a list in status is too short", func() {
		self["status"] = map[string]any{"hosts": []any{"a"}}

		_, err := selfType.NewRenderer(self).Render(map[string]any{"value": "${self.status.hosts[1]}"})

		Expect(err).To(MatchError(ContainSubstring("index out of bounds")))
	})

	It("fails rather than waits when a key from another field isn't in status", func() {
		self["status"] = map[string]any{"db": map[string]any{}}

		_, err := selfType.NewRenderer(self).Render(map[string]any{"value": "${self.status.db[self.spec.colour]}"})

		Expect(err).To(MatchError(ContainSubstring("no such key")))
	})

	DescribeTable("waits for a status field", func(value, field string) {
		self["status"] = map[string]any{"nodes": []any{map[string]any{"name": "a"}}}
		_, err := selfType.NewRenderer(self).Render(map[string]any{"value": value})

		var waiting expressions.WaitingError
		Expect(errors.As(err, &waiting)).To(BeTrue(), "got %v", err)
		Expect(waiting).To(MatchError("waiting for " + field))
	},
		Entry("that isn't set", "http://${self.status.host}", "self.status.host"),
		Entry("read by key", "${self.status['host']}", "self.status.host"),
		Entry("whose parent isn't set", "${self.status.db.host}", "self.status.db.host"),
		Entry("in the branch that ran", "${self.spec.size > 3 ? self.status.host : self.spec.colour}", "self.status.host"),
		Entry("of an object a condition chooses", "${(self.spec.size > 3 ? self.status : self.status.other).host}", "self.status.host"),
		Entry("that is a list", "${self.status.hosts[0]}", "self.status.hosts[0]"),
		Entry("of an item in a list that isn't set", "${self.status.hosts[0].ip}", "self.status.hosts[0].ip"),
		Entry("of an item in a list that is set", "${self.status.nodes[0].ip}", "self.status.nodes[0].ip"),
		Entry("read by a key from another field", "${self.status.db[self.spec.colour]}", "self.status.db"),
		Entry("whose parent has() needs", "${has(self.status.db.host) ? 'a' : 'b'}", "self.status.db"),
	)

	DescribeTable("fails on an unset field outside the status, naming the expression", func(expression, field string) {
		_, err := selfType.NewRenderer(self).Render(map[string]any{"value": "${" + expression + "}"})

		Expect(err).To(MatchError(fmt.Sprintf(`value: expression "%s": no such key: %s`, expression, field)))
		Expect(errors.As(err, &expressions.WaitingError{})).To(BeFalse())
	},
		Entry("on its own", "self.spec.colour", "colour"),
		Entry("as the fallback for a status field", "has(self.status.host) ? self.status.host : self.spec.colour", "colour"),
		Entry("as the fallback for a status field with the same name",
			"has(self.status.colour) ? self.status.colour : self.spec.colour", "colour"),
		Entry("as a nested fallback",
			"has(self.status.a) ? self.status.a : has(self.status.b) ? self.status.b : self.metadata.labels['a']", "a"),
	)

	It("fails rather than waits when another expression in the same text has failed", func() {
		_, err := selfType.NewRenderer(self).Render(map[string]any{"value": "${self.status.host}-${self.spec.colour}"})

		Expect(err).To(MatchError(`value: expression "self.spec.colour": no such key: colour`))
	})

	It("fails rather than waits when another expression has failed", func() {
		_, err := selfType.NewRenderer(self).Render(map[string]any{"a": "${self.status.host}", "b": "${self.spec.colour}"})

		Expect(err).To(MatchError(`b: expression "self.spec.colour": no such key: colour`))
	})

	It("fails when an undeclared field turns out to be a list inside a longer text", func() {
		self["status"] = map[string]any{"hosts": []any{"a"}}

		_, err := selfType.NewRenderer(self).Render(map[string]any{"value": "x-${self.status.hosts}"})

		Expect(err).To(MatchError(`value: expression "self.status.hosts": a list can't be part of text`))
	})

	DescribeTable("fails on a result a manifest can't hold", func(value, message string) {
		_, err := selfType.NewRenderer(self).Render(map[string]any{"value": value})

		Expect(err).To(MatchError(ContainSubstring(message)))
	},
		Entry("infinity", "${self.spec.ratio / 0.0}", "not a finite number"),
		Entry("a duration in a list", "${[duration('1h')]}", "convert it, for example with string()"),
		Entry("an object whose keys aren't text", "${{1: 'a'}}", "keys must be text"),
	)

	Describe("the size limit", func() {
		const tooLarge = "the step's expressions give more than the limit of 10 MiB together"

		DescribeTable("stops a cheap expression with a huge result", func(repeated string, times int) {
			expression := "[[1]]" + strings.Repeat(repeated, times)

			_, err := selfType.NewRenderer(self).Render(map[string]any{"value": "${" + expression + "}"})

			Expect(err).To(MatchError(tooLarge))
		},
			Entry("from nesting a list", ".map(a, [a, a])", 21),
			Entry("from joining a list to itself", ".map(a, a + a)", 21),
		)

		It("counts text, across the step's manifests", func() {
			self["spec"].(map[string]any)["colour"] = strings.Repeat("x", 3<<20)
			renderer := selfType.NewRenderer(self)

			_, err := renderer.Render(map[string]any{"a": "${self.spec.colour}", "b": "x${self.spec.colour}"})
			Expect(err).NotTo(HaveOccurred())
			_, err = renderer.Render(map[string]any{"a": "x${self.spec.colour}", "b": "${self.spec.colour}"})
			Expect(err).To(MatchError(tooLarge))
		})
	})

	Describe("the cost limits", func() {
		BeforeEach(func() {
			var ports []any
			for i := range 2000 {
				ports = append(ports, map[string]any{"number": int64(i)})
			}
			self["spec"].(map[string]any)["ports"] = ports
		})

		It("stops an expression that costs too much", func() {
			_, err := selfType.NewRenderer(self).Render(map[string]any{
				"value": "${self.spec.ports.map(a, self.spec.ports.map(b, a.number * b.number))}",
			})

			Expect(err).To(MatchError(ContainSubstring("costs more than the limit of 1000000")))
		})

		It("stops a step whose expressions cost too much together, across its manifests", func() {
			renderer := selfType.NewRenderer(self)
			manifest := map[string]any{}
			for i := range 200 {
				manifest[fmt.Sprintf("value%d", i)] = "${self.spec.ports.map(a, a.number).size()}"
			}

			_, err := renderer.Render(manifest)
			Expect(err).NotTo(HaveOccurred())
			_, err = renderer.Render(manifest)
			Expect(err).To(MatchError(ContainSubstring("the step's expressions cost more than the limit of 10000000 together")))
		})
	})
})
