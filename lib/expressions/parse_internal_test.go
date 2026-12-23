package expressions

import (
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("Finding expressions in text", func() {
	DescribeTable("parse splits text into literals and expressions", func(text string, expected []part) {
		Expect(parse(text)).To(Equal(expected))
	},
		Entry("plain text", "blue", []part{{literal: "blue"}}),
		Entry("a whole value", "${self.spec.size}", []part{{expression: "self.spec.size"}}),
		Entry("inside a string", "${self.metadata.name}-db", []part{{expression: "self.metadata.name"}, {literal: "-db"}}),
		Entry("two expressions", "a${self.a}b${self.b}", []part{{literal: "a"}, {expression: "self.a"}, {literal: "b"}, {expression: "self.b"}}),
		Entry("a literal", "echo $${HOME}", []part{{literal: "echo ${HOME}"}}),
		Entry("a dollar before a literal", "$$${HOME}", []part{{literal: "$${HOME}"}}),
		Entry("a dollar with no brace", "costs $5", []part{{literal: "costs $5"}}),
		Entry("a brace in a CEL string", `${self.spec.on ? "}" : "{}"}`, []part{{expression: `self.spec.on ? "}" : "{}"`}}),
		Entry("a brace in a single-quoted CEL string", `${'}'}`, []part{{expression: `'}'`}}),
		Entry("an escaped quote in a CEL string", `${"\"}"}`, []part{{expression: `"\"}"`}}),
		Entry("a raw CEL string ending in a backslash", `${r"\"}`, []part{{expression: `r"\"`}}),
		Entry("quotes and a brace in a triple-quoted CEL string", `${"""a"}b"""}`, []part{{expression: `"""a"}b"""`}}),
		Entry("a CEL map", `${{"a": 1}}`, []part{{expression: `{"a": 1}`}}),
	)

	DescribeTable("parse refuses", func(text, message string) {
		_, err := parse(text)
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

		_, err := parse("${" + strings.Repeat("'a' ", 100_000))

		Expect(err).To(MatchError(ContainSubstring("has no closing }")))
		Expect(time.Since(start)).To(BeNumerically("<", 2*time.Second))
	})

	It("gives back any value after escaping and unescaping it", func() {
		value := map[string]any{"${key}": []any{"${var:=default}", "$${x}", "$$${y}", int64(5), true, nil}}

		Expect(UnescapeLiterals(EscapeLiterals(value))).To(Equal(value))
	})

	It("escapes text so that it holds no expressions", func() {
		Expect(EscapeLiterals("${var:=default}")).To(Equal("$${var:=default}"))
		Expect(parse(EscapeLiterals("$${x} ${y}").(string))).To(Equal([]part{{literal: "$${x} ${y}"}}))
	})

	It("leaves the value it is given unchanged", func() {
		value := map[string]any{"list": []any{"${x}"}}

		EscapeLiterals(value)

		Expect(value).To(Equal(map[string]any{"list": []any{"${x}"}}))
	})
})
