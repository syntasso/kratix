package dryrun_test

import (
	"testing"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

func TestDryRun(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "DryRun Suite")
}
