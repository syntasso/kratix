//go:build perf

package system_test

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"strconv"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/uuid"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/tools/clientcmd"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/yaml"

	v1 "github.com/syntasso/kratix/api/v1"
	"github.com/syntasso/kratix/api/v1alpha1"
	"github.com/syntasso/kratix/lib/compression"
	"github.com/syntasso/kratix/test/kubeutils"
)

const benchmarkNamespace = "kratix-manifests-benchmark"

var _ = Describe("Manifests rollout", Serial, Label("perf"), func() {
	It("updates every existing Work in place", func(ctx SpecContext) {
		n, err := strconv.Atoi(getEnvOrDefault("PERF_N", "100"))
		Expect(err).NotTo(HaveOccurred())
		Expect(n).To(BeNumerically(">", 0))
		Expect(platform.Context).To(HavePrefix("kind-"), "use a disposable Kind cluster")
		kubeutils.SetTimeoutAndInterval(6*time.Minute, time.Second)
		c := benchmarkClient()
		// A concurrent run could turn off the v1 API while this run still needs it.
		ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: benchmarkNamespace}}
		Expect(c.Create(ctx, ns)).To(Succeed(), "the benchmark needs an unused namespace")
		DeferCleanup(func() { platform.Kubectl("delete", "namespace", ns.Name, "--timeout=3m") })

		served := platform.Kubectl("get", "crd", promiseCRDName, "-o=jsonpath={.spec.versions[?(@.name=='v1')].served}")
		Expect(served).To(BeElementOf("true", "false"), "install Kratix with the v1 Promise API")
		if served == "false" {
			setPromiseV1Served(true)
			DeferCleanup(setPromiseV1Served, false)
		}

		promise := createBenchmarkPromise(ctx, c)
		pending := createRequests(ctx, c, promise, n)
		selector := client.MatchingLabels{v1alpha1.PromiseNameLabel: promise.Name, "kratix.io/step": "config"}
		works := &v1alpha1.WorkList{}
		Eventually(ctx, func(g Gomega) {
			g.Expect(c.List(ctx, works, client.InNamespace(benchmarkNamespace), selector)).To(Succeed())
			g.Expect(works.Items).To(HaveLen(n))
			for i := range works.Items {
				work := &works.Items[i]
				g.Expect(pending).To(HaveKey(work.Spec.ResourceName))
				g.Expect(workColour(work)).To(Equal("blue"))
				pending[work.Spec.ResourceName] = work.UID
			}
		}, 10*time.Minute, time.Second).Should(Succeed())

		// Start at the blue snapshot so even the first update is observed.
		stream, err := c.Watch(ctx, &v1alpha1.WorkList{}, client.InNamespace(benchmarkNamespace), selector,
			&client.ListOptions{Raw: &metav1.ListOptions{ResourceVersion: works.ResourceVersion}})
		Expect(err).NotTo(HaveOccurred())
		defer stream.Stop()
		By(fmt.Sprintf("updating %d blue Works to green", n))
		patch := client.RawPatch(types.JSONPatchType, []byte(`[{"op":"replace","path":"/spec/resource/steps/0/manifests/0/data/colour","value":"green"}]`))
		start := time.Now()
		Expect(c.Patch(ctx, promise, patch)).To(Succeed())
		reportRollout(observeRollout(ctx, stream, pending, start))
	}, SpecTimeout(20*time.Minute))
})

func benchmarkClient() client.WithWatch {
	GinkgoHelper()
	rules := clientcmd.NewDefaultClientConfigLoadingRules()
	overrides := &clientcmd.ConfigOverrides{CurrentContext: platform.Context}
	cfg, err := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(rules, overrides).ClientConfig()
	Expect(err).NotTo(HaveOccurred())
	scheme := runtime.NewScheme()
	Expect(v1.AddToScheme(scheme)).To(Succeed())
	Expect(v1alpha1.AddToScheme(scheme)).To(Succeed())
	Expect(corev1.AddToScheme(scheme)).To(Succeed())
	c, err := client.NewWithWatch(cfg, client.Options{Scheme: scheme})
	Expect(err).NotTo(HaveOccurred())
	return c
}

func createBenchmarkPromise(ctx context.Context, c client.Client) *v1.Promise {
	GinkgoHelper()
	data, err := os.ReadFile("assets/performance/promise.yaml")
	Expect(err).NotTo(HaveOccurred())
	promise := &v1.Promise{}
	run := string(uuid.NewUUID())[:8]
	fixture := strings.NewReplacer("RUN", run, "BENCHMARK_NAMESPACE", benchmarkNamespace)
	Expect(yaml.Unmarshal([]byte(fixture.Replace(string(data))), promise)).To(Succeed())
	Eventually(ctx, func() error { return c.Create(ctx, promise) }, time.Minute, time.Second).Should(Succeed())
	DeferCleanup(func() {
		platform.Kubectl("delete", "promises.v1alpha1.platform.kratix.io", promise.Name, "--timeout=5m")
	})
	Eventually(ctx, func() string {
		return platform.Kubectl("get", "promises.v1alpha1.platform.kratix.io", promise.Name, "-o=jsonpath={.status.status}")
	}, time.Minute, time.Second).Should(Equal("Available"))
	return promise
}

func createRequests(ctx context.Context, c client.Client, promise *v1.Promise, n int) map[string]types.UID {
	GinkgoHelper()
	crd := &unstructured.Unstructured{}
	Expect(crd.UnmarshalJSON(promise.Spec.API.Raw)).To(Succeed())
	kind, _, err := unstructured.NestedString(crd.Object, "spec", "names", "kind")
	Expect(err).NotTo(HaveOccurred())
	pending := make(map[string]types.UID, n)
	for i := range n {
		request := &unstructured.Unstructured{}
		request.SetAPIVersion("test.kratix.io/v1alpha1")
		request.SetKind(kind)
		request.SetNamespace(benchmarkNamespace)
		request.SetName(fmt.Sprintf("request-%05d", i))
		request.Object["spec"] = map[string]any{"colour": "blue"}
		Expect(c.Create(ctx, request)).To(Succeed())
		pending[request.GetName()] = ""
	}
	return pending
}

func workColour(work *v1alpha1.Work) string {
	GinkgoHelper()
	Expect(work.Spec.WorkloadGroups).To(HaveLen(1))
	group := work.Spec.WorkloadGroups[0]
	Expect(group.Workloads).To(HaveLen(1))
	data, err := compression.DecompressContent([]byte(group.Workloads[0].Content))
	Expect(err).NotTo(HaveOccurred())
	var cm corev1.ConfigMap
	Expect(yaml.Unmarshal(data, &cm)).To(Succeed())
	return cm.Data["colour"]
}

func observeRollout(ctx context.Context, stream watch.Interface, pending map[string]types.UID, start time.Time) []time.Duration {
	GinkgoHelper()
	times := make([]time.Duration, 0, len(pending))
	for len(pending) > 0 {
		select {
		case <-ctx.Done():
			Fail(fmt.Sprintf("timed out with %d Works outstanding", len(pending)))
		case event, ok := <-stream.ResultChan():
			Expect(ok).To(BeTrue(), "watch closed with %d Works outstanding", len(pending))
			Expect(event.Type).NotTo(Equal(watch.Error), "watch failed: %v", event.Object)
			if event.Type == watch.Bookmark {
				continue
			}
			work := event.Object.(*v1alpha1.Work)
			Expect(event.Type).NotTo(Equal(watch.Deleted), "deleted %s", work.Name)
			if uid, waiting := pending[work.Spec.ResourceName]; waiting {
				Expect(work.UID).To(Equal(uid))
				if workColour(work) == "green" {
					times = append(times, time.Since(start))
					delete(pending, work.Spec.ResourceName)
				}
			}
		}
	}
	return times
}

func reportRollout(times []time.Duration) {
	// Watch observations are chronological.
	n := len(times)
	pick := func(p float64) time.Duration { return times[int(math.Ceil(p*float64(n)))-1] }
	p50, p95, total := pick(.50).Seconds(), pick(.95).Seconds(), times[n-1].Seconds()
	rate := float64(n) / total
	result := map[string]any{
		"scenario": "manifests-update", "requests": n,
		"p50_seconds": p50, "p95_seconds": p95,
		"total_seconds": total, "works_per_second": rate,
	}
	data, err := json.Marshal(result)
	Expect(err).NotTo(HaveOccurred())
	GinkgoWriter.Printf("\nRequests\tp50\tp95\tTotal\tWorks/s\n%d\t%.3fs\t%.3fs\t%.3fs\t%.2f\n%s\n",
		n, p50, p95, total, rate, data)
	if path := os.Getenv("PERF_RESULT_PATH"); path != "" {
		Expect(os.WriteFile(path, data, 0o600)).To(Succeed())
	}
}
