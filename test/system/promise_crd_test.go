package system_test

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("Promise CRD", func() {
	It("serves and stores only v1alpha1", func() {
		versionField := func(version, field string) string {
			return platform.Kubectl("get", "crd", "promises.platform.kratix.io",
				`-o=jsonpath={.spec.versions[?(@.name=="`+version+`")].`+field+`}`)
		}

		Expect(versionField("v1", "served")).To(Equal("false"))
		Expect(versionField("v1alpha1", "served")).To(Equal("true"))
		Expect(versionField("v1alpha1", "storage")).To(Equal("true"))
	})
})
