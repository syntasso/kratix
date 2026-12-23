package expressions_test

import (
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/syntasso/kratix/lib/expressions"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/utils/ptr"
)

var _ = Describe("Checking the expressions in a manifest", func() {
	var selfType *expressions.SelfType

	BeforeEach(func() {
		selfType = newSelfType(true)
	})

	DescribeTable("accepts", func(value string) {
		Expect(selfType.Check(map[string]any{"data": map[string]any{"value": value}})).To(Succeed())
	},
		Entry("a spec field", "${self.spec.size}"),
		Entry("a field with a dash", "${self.spec.`my-field`}"),
		Entry("a field of a list item", "${self.spec.ports[0].number}"),
		Entry("free-form values", "${self.spec.values.replicas}"),
		Entry("a field that allows any properties", "${self.spec.anything.replicas}"),
		Entry("an optional with a fallback", "${self.status.?host.orValue('none')}"),
		Entry("a duration as part of text", "for ${duration('1h')}"),
		Entry("a field that can be a number or text", "${self.spec.limit}"),
		Entry("an undeclared status field", "${self.status.host}"),
		Entry("Kratix's own status", "${self.status.kratix.steps}"),
		Entry("the name and namespace", "${self.metadata.namespace}/${self.metadata.name}"),
		Entry("a label", "${self.metadata.labels['acme.org/team']}"),
		Entry("an annotation", "${self.metadata.annotations['acme.org/team']}"),
		Entry("a whole object", "${self.spec}"),
		Entry("an undeclared field as part of text", "http://${self.status.host}"),
		Entry("an object made by transformMap()", "${self.spec.values.transformMap(k, v, v)}"),
		Entry("a literal", "$${NOT_CEL}"),
	)

	DescribeTable("refuses", func(manifest map[string]any, message string) {
		Expect(selfType.Check(manifest)).To(MatchError(message))
	},
		Entry("an unknown spec field", map[string]any{"data": map[string]any{"size": "${self.spec.sise}"}},
			`data.size: expression "self.spec.sise": undefined field 'sise'`),
		Entry("mismatched types", map[string]any{"data": map[string]any{"a": "${'a' + self.spec.size}"}},
			`data.a: expression "'a' + self.spec.size": found no matching overload for '_+_' applied to '(string, int)'`),
		Entry("another step", map[string]any{"data": map[string]any{"a": "${db.results.host}"}},
			`data.a: expression "db.results.host": undeclared reference to 'db' (in container '')`),
		Entry("a list as part of text", map[string]any{"args": []any{"ports: ${self.spec.ports}"}},
			`args[0]: expression "self.spec.ports": a list can't be part of text`),
		Entry("an object as part of text", map[string]any{"a": "spec: ${self.spec}"},
			`a: expression "self.spec": an object can't be part of text`),
		Entry("null as part of text", map[string]any{"a": "x${null}"},
			`a: expression "null": null can't be part of text`),
		Entry("a value a manifest can't hold", map[string]any{"a": "${duration('1h')}"},
			`a: expression "duration('1h')": a manifest can't hold a google.protobuf.Duration; convert it, for example with string()`),
		Entry("an optional", map[string]any{"a": "${self.status.?host}"},
			`a: expression "self.status.?host": an optional needs a fallback; add .orValue(...)`),
		Entry("an optional as part of text", map[string]any{"a": "x${self.status.?host}"},
			`a: expression "self.status.?host": an optional needs a fallback; add .orValue(...)`),
		Entry("a loop over the result of transformMap()", map[string]any{"a": "${self.metadata.labels.transformMap(k, v, v).map(k, k)}"},
			`a: expression "self.metadata.labels.transformMap(k, v, v).map(k, k)": `+
				"can't loop over the result of transformMap(), as it has no fixed order; loop over the original map"),
		Entry("an unclosed expression", map[string]any{"a": "${self.spec.size"},
			`a: "${self.spec.size" has no closing }; write $${ for a literal ${`),
		Entry("an expression in a key", map[string]any{"data": map[string]any{"${self.metadata.name}": "x"}},
			`data: key "${self.metadata.name}": expressions can only be used in values`),
	)

	It("accepts any spec field when the API keeps unknown fields and doesn't declare a spec", func() {
		selfType, err := expressions.NewSelfType(&apiextensionsv1.JSONSchemaProps{Type: "object", XPreserveUnknownFields: ptr.To(true)}, true)
		Expect(err).NotTo(HaveOccurred())

		Expect(selfType.Check(map[string]any{"value": "${self.spec.size}"})).To(Succeed())
	})

	Describe("the limit on optMap() and optFlatMap()", func() {
		chained := func(calls int) map[string]any {
			return map[string]any{"a": "${optional.of(1)" + strings.Repeat(".optMap(v, v)", calls-1) + ".optFlatMap (v, optional.of(v)).orValue(1)}"}
		}

		It("accepts 6 in one expression", func() {
			Expect(selfType.Check(chained(6))).To(Succeed())
		})

		It("refuses more, as each one makes the check several times slower", func() {
			Expect(selfType.Check(chained(7))).To(MatchError(HaveSuffix("uses optMap() and optFlatMap() 7 times, more than the limit of 6")))
		})
	})

	It("reports every problem, in the order of the keys", func() {
		err := selfType.Check(map[string]any{"b": "${self.spec.two}", "a": "${self.spec.one}"})

		Expect(err).To(MatchError(`a: expression "self.spec.one": undefined field 'one'` + "\n" +
			`b: expression "self.spec.two": undefined field 'two'`))
	})

	It("accepts a literal in a key", func() {
		Expect(selfType.Check(map[string]any{"$${HOME}": "x"})).To(Succeed())
	})

	It("doesn't offer a namespace for a cluster-scoped kind", func() {
		Expect(newSelfType(false).Check(map[string]any{"a": "${self.metadata.namespace}"})).
			To(MatchError(`a: expression "self.metadata.namespace": undefined field 'namespace'`))
	})

	It("offers no spec without a schema", func() {
		withoutSchema, err := expressions.NewSelfType(nil, true)
		Expect(err).NotTo(HaveOccurred())

		Expect(withoutSchema.Check(map[string]any{"a": "${self.metadata.name}"})).To(Succeed())
		Expect(withoutSchema.Check(map[string]any{"a": "${self.spec}"})).
			To(MatchError(`a: expression "self.spec": undefined field 'spec'`))
	})
})

func newSelfType(namespaced bool) *expressions.SelfType {
	GinkgoHelper()
	selfType, err := expressions.NewSelfType(databaseSchema(), namespaced)
	Expect(err).NotTo(HaveOccurred())
	return selfType
}

func databaseSchema() *apiextensionsv1.JSONSchemaProps {
	port := apiextensionsv1.JSONSchemaProps{Type: "object", Properties: map[string]apiextensionsv1.JSONSchemaProps{
		"number": {Type: "integer"},
	}}
	return &apiextensionsv1.JSONSchemaProps{Type: "object", Properties: map[string]apiextensionsv1.JSONSchemaProps{
		"spec": {Type: "object", Properties: map[string]apiextensionsv1.JSONSchemaProps{
			"size":     {Type: "integer"},
			"colour":   {Type: "string"},
			"ratio":    {Type: "number"},
			"my-field": {Type: "string"},
			"limit":    {XIntOrString: true},
			"ports":    {Type: "array", Items: &apiextensionsv1.JSONSchemaPropsOrArray{Schema: &port}},
			"anything": {Type: "object", AdditionalProperties: &apiextensionsv1.JSONSchemaPropsOrBool{Allows: true}},
			"values":   {Type: "object", XPreserveUnknownFields: ptr.To(true)},
		}},
		"status": {Type: "object", Properties: map[string]apiextensionsv1.JSONSchemaProps{
			"load": {Type: "number"},
		}},
	}}
}
