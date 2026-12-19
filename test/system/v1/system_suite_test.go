package system_test

import (
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/syntasso/kratix/test/kubeutils"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

const promiseCRDName = "promises.platform.kratix.io"

var platform *kubeutils.Cluster

func TestSystem(t *testing.T) {
	RegisterFailHandler(Fail)
	// Labelled at suite level so a new v1 spec can't miss the promise-v1 CI shard.
	RunSpecs(t, "System Suite v1", Label("promise-v1"))
}

var _ = BeforeSuite(func() {
	platform = &kubeutils.Cluster{
		Context: getEnvOrDefault("PLATFORM_CONTEXT", "kind-platform"),
		Name:    getEnvOrDefault("PLATFORM_NAME", "platform-cluster")}

	kubeutils.SetTimeoutAndInterval(30*time.Second, 2*time.Second)
})

func getEnvOrDefault(envVar, defaultValue string) string {
	value := os.Getenv(envVar)
	if value == "" {
		return defaultValue
	}
	return value
}

func setPromiseV1Served(served bool) {
	GinkgoHelper()
	versionNames := strings.Fields(platform.Kubectl("get", "crd", promiseCRDName, "-o=jsonpath={.spec.versions[*].name}"))
	v1Index := slices.Index(versionNames, "v1")
	Expect(v1Index).NotTo(Equal(-1))

	patch := fmt.Sprintf(`[{"op":"replace","path":"/spec/versions/%d/served","value":%t}]`, v1Index, served)
	platform.Kubectl("patch", "crd", promiseCRDName, "--type=json", "-p", patch)
}
