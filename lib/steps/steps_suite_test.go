package steps_test

import (
	"testing"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

const pipelineAdapterImage = "pipeline-adapter:latest"

func TestSteps(t *testing.T) {
	RegisterFailHandler(Fail)
	t.Setenv("PIPELINE_ADAPTER_IMG", pipelineAdapterImage)
	t.Setenv("WC_IMG", "work-creator:latest")

	RunSpecs(t, "Steps Suite")
}
