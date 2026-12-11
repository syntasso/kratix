package kstatus_test

import (
	"testing"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

func TestKstatus(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "Kstatus Suite")
}
