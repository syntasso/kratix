package expressions_test

import (
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/syntasso/kratix/lib/expressions"
)

var _ = Describe("Finding expressions in text", func() {
	DescribeTable("parse splits text into literals and expressions", func(text string, expected []expressions.Part) {
		Expect(expressions.Parse(text)).To(Equal(expected))
	},
		Entry("plain text", "blue", []expressions.Part{{Literal: "blue"}}),
		Entry("a whole value", "${self.spec.size}", []expressions.Part{{Expression: "self.spec.size"}}),
		Entry("inside a string", "${self.metadata.name}-db", []expressions.Part{{Expression: "self.metadata.name"}, {Literal: "-db"}}),
		Entry("two expressions", "a${self.a}b${self.b}", []expressions.Part{{Literal: "a"}, {Expression: "self.a"}, {Literal: "b"}, {Expression: "self.b"}}),
		Entry("a literal", "echo $${HOME}", []expressions.Part{{Literal: "echo ${HOME}"}}),
		Entry("a dollar before a literal", "$$${HOME}", []expressions.Part{{Literal: "$${HOME}"}}),
		Entry("a dollar with no brace", "costs $5", []expressions.Part{{Literal: "costs $5"}}),
		Entry("a brace in a CEL string", `${self.spec.on ? "}" : "{}"}`, []expressions.Part{{Expression: `self.spec.on ? "}" : "{}"`}}),
		Entry("a brace in a single-quoted CEL string", `${'}'}`, []expressions.Part{{Expression: `'}'`}}),
		Entry("an escaped quote in a CEL string", `${"\"}"}`, []expressions.Part{{Expression: `"\"}"`}}),
		Entry("a raw CEL string ending in a backslash", `${r"\"}`, []expressions.Part{{Expression: `r"\"`}}),
		Entry("quotes and a brace in a triple-quoted CEL string", `${"""a"}b"""}`, []expressions.Part{{Expression: `"""a"}b"""`}}),
		Entry("a CEL map", `${{"a": 1}}`, []expressions.Part{{Expression: `{"a": 1}`}}),
	)

	DescribeTable("parse refuses", func(text, message string) {
		_, err := expressions.Parse(text)
		Expect(err).To(MatchError(message))
	},
		Entry("an unclosed expression", "${self.spec.size", `"${self.spec.size" has no closing }; write $${ for a literal ${`),
		Entry("an unclosed CEL string", `${"a}`, `"${"a}" has no closing }; write $${ for a literal ${`),
		Entry("an empty expression", "${ }", `"${ }" has an empty expression; write $${ for a literal ${`),
		Entry("an unclosed expression in a long script, quoting only where it starts",
			"#!/bin/sh\necho ${HOME\nexit 0", `"${HOME" has no closing }; write $${ for a literal ${`),
	)

	It("quickly refuses a large text with an unclosed expression", func() {
		start := time.Now()

		_, err := expressions.Parse("${" + strings.Repeat("'a' ", 100_000))

		Expect(err).To(MatchError(ContainSubstring("has no closing }")))
		Expect(time.Since(start)).To(BeNumerically("<", 2*time.Second))
	})

	It("gives back any value after escaping and unescaping it", func() {
		value := map[string]any{"${key}": []any{"${var:=default}", "$${x}", "$$${y}", int64(5), true, nil}}

		Expect(expressions.UnescapeLiterals(expressions.EscapeLiterals(value))).To(Equal(value))
	})

	It("escapes text so that it holds no expressions", func() {
		Expect(expressions.EscapeLiterals("${var:=default}")).To(Equal("$${var:=default}"))
		Expect(expressions.Parse(expressions.EscapeLiterals("$${x} ${y}").(string))).To(Equal([]expressions.Part{{Literal: "$${x} ${y}"}}))
	})

	It("leaves the value it is given unchanged", func() {
		value := map[string]any{"list": []any{"${x}"}}

		expressions.EscapeLiterals(value)

		Expect(value).To(Equal(map[string]any{"list": []any{"${x}"}}))
	})
})
