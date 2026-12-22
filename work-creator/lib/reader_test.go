package lib_test

import (
	"context"
	"errors"
	"os"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/syntasso/kratix/api/v1alpha1"
	"github.com/syntasso/kratix/work-creator/lib"
	"github.com/syntasso/kratix/work-creator/lib/helpers"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/testing"
	"sigs.k8s.io/yaml"
)

var _ = Describe("Reader", func() {
	var (
		tempDir    string
		fakeClient dynamic.Interface

		subject   lib.Reader
		params    *helpers.Parameters
		ctx       context.Context
		outputLog *os.File
	)

	BeforeEach(func() {
		var err error
		tempDir, err = os.MkdirTemp("", "reader-test")
		Expect(err).NotTo(HaveOccurred())

		ctx = context.Background()

		params = &helpers.Parameters{
			InputDir:        tempDir,
			ObjectGroup:     "group",
			ObjectName:      "name-foo",
			ObjectVersion:   "version",
			ObjectNamespace: "ns-foo",
			CRDPlural:       "thekinds",

			PromiseName:   "test-promise",
			ClusterScoped: false,
		}

		originalGetInputDir := helpers.GetParametersFromEnv
		originalGetK8sClient := helpers.GetK8sClient
		helpers.GetParametersFromEnv = func() *helpers.Parameters {
			return params
		}
		helpers.GetK8sClient = func() (dynamic.Interface, error) {
			return fakeClient, nil
		}
		DeferCleanup(func() {
			helpers.GetParametersFromEnv = originalGetInputDir
			helpers.GetK8sClient = originalGetK8sClient
		})

		promise := v1alpha1.Promise{
			TypeMeta: metav1.TypeMeta{
				APIVersion: "platform.kratix.io/v1alpha1",
				Kind:       "Promise",
			},
			ObjectMeta: metav1.ObjectMeta{
				Name: "test-promise",
			},
		}

		scheme := runtime.NewScheme()
		v1alpha1.AddToScheme(scheme)

		fakeClient = fake.NewSimpleDynamicClient(scheme,
			newUnstructured("ns-foo", "name-foo"),
			&promise,
		)

		outputLog, err = os.CreateTemp(tempDir, "output")
		Expect(err).NotTo(HaveOccurred())

		subject = lib.Reader{
			Out: outputLog,
		}
	})

	AfterEach(func() {
		outputLog.Close()
		Expect(os.RemoveAll(tempDir)).To(Succeed())
	})

	Describe("dry-run pipeline input", func() {
		var request *unstructured.Unstructured

		BeforeEach(func() {
			GinkgoT().Setenv("KRATIX_DRY_RUN", "true")
			request = newUnstructured("ns-foo", "name-foo")
			request.SetLabels(map[string]string{
				"team":                              "blue",
				"kratix.io/project":                 "catalogue",
				"kratix.io/promise-name":            "redis",
				"kratix.io/dry-run":                 "true",
				"kratix.io/dry-run-owner":           "preview",
				"kratix.io/dry-run-owner-namespace": "ns-foo",
			})
			request.SetAnnotations(map[string]string{
				"kratix.io/dry-run-resource-name":      "service",
				"kratix.io/dry-run-resource-namespace": "production",
				"commit":                               "new",
				"pr":                                   "123",
			})
		})

		readInput := func() *unstructured.Unstructured {
			GinkgoHelper()
			Expect(subject.Run(ctx)).To(Succeed())
			data, err := os.ReadFile(params.GetObjectPath())
			Expect(err).NotTo(HaveOccurred())
			var object unstructured.Unstructured
			Expect(yaml.Unmarshal(data, &object)).To(Succeed())
			return &object
		}

		It("falls back to the temporary request on lookup failure", func() {
			client := fake.NewSimpleDynamicClient(runtime.NewScheme(), request)
			client.PrependReactor("get", "thekinds", func(action testing.Action) (bool, runtime.Object, error) {
				if action.GetNamespace() == "production" {
					return true, nil, errors.New("lookup failed")
				}
				return false, nil, nil
			})
			fakeClient = client

			input := readInput()
			Expect(input.GetName()).To(Equal("name-foo"))
			Expect(input.GetNamespace()).To(Equal("ns-foo"))
			Expect(input.GetAnnotations()).To(Equal(map[string]string{
				"kratix.io/dry-run-resource-name":      "service",
				"kratix.io/dry-run-resource-namespace": "production",
				"commit":                               "new",
				"pr":                                   "123",
			}))
		})

		It("leaves the request unchanged outside a dry run", func() {
			GinkgoT().Setenv("KRATIX_DRY_RUN", "false")
			fakeClient = fake.NewSimpleDynamicClient(runtime.NewScheme(), request)

			input := readInput()
			Expect(input.GetName()).To(Equal("name-foo"))
			Expect(input.GetLabels()).To(Equal(request.GetLabels()))
			Expect(input.GetAnnotations()).To(Equal(request.GetAnnotations()))
		})

		It("overlays proposed keys on live metadata without transferring dry-run controls", func() {
			annotations := request.GetAnnotations()
			annotations["kratix.io/trace-parent"] = "temporary"
			request.SetAnnotations(annotations)
			live := newUnstructured("production", "service")
			live.SetUID("live-uid")
			live.SetLabels(map[string]string{"team": "red", "env": "prod", "kratix.io/promise-name": "redis"})
			live.SetAnnotations(map[string]string{"commit": "old", "ticket": "42"})
			live.Object["spec"] = map[string]interface{}{"test": "old"}
			fakeClient = fake.NewSimpleDynamicClient(runtime.NewScheme(), request, live)

			input := readInput()
			Expect(input.GetName()).To(Equal("service"))
			Expect(input.GetNamespace()).To(Equal("production"))
			Expect(string(input.GetUID())).To(Equal("live-uid"))
			Expect(input.Object["spec"]).To(HaveKeyWithValue("test", "bar"))
			Expect(input.GetLabels()).To(Equal(map[string]string{
				"team": "blue", "env": "prod", "kratix.io/project": "catalogue",
				"kratix.io/promise-name": "redis",
			}))
			Expect(input.GetAnnotations()).To(Equal(map[string]string{
				"commit": "new", "pr": "123", "ticket": "42",
			}))
		})

		It("leaves absent live metadata absent for a spec-only proposal", func() {
			request.SetLabels(map[string]string{"kratix.io/dry-run": "true", "kratix.io/promise-name": "redis"})
			annotations := request.GetAnnotations()
			delete(annotations, "commit")
			delete(annotations, "pr")
			request.SetAnnotations(annotations)
			fakeClient = fake.NewSimpleDynamicClient(runtime.NewScheme(), request, newUnstructured("production", "service"))
			input := readInput()
			Expect(input.GetName()).To(Equal("service"))
			Expect(input.Object["metadata"]).NotTo(HaveKey("labels"))
			Expect(input.Object["metadata"]).NotTo(HaveKey("annotations"))
		})

		It("adds annotations to an unannotated live request without adding labels", func() {
			live := newUnstructured("production", "service")
			request.SetLabels(nil)
			annotations := request.GetAnnotations()
			delete(annotations, "commit")
			request.SetAnnotations(annotations)
			fakeClient = fake.NewSimpleDynamicClient(runtime.NewScheme(), request, live)

			input := readInput()
			Expect(input.GetAnnotations()).To(Equal(map[string]string{"pr": "123"}))
			Expect(input.GetLabels()).To(BeNil())
		})

		It("keeps the intended identity and Kratix labels for a new request", func() {
			fakeClient = fake.NewSimpleDynamicClient(runtime.NewScheme(), request)

			input := readInput()
			Expect(input.GetName()).To(Equal("service"))
			Expect(input.GetNamespace()).To(Equal("production"))
			Expect(input.GetLabels()).To(Equal(map[string]string{
				"kratix.io/promise-name":            "redis",
				"kratix.io/dry-run":                 "true",
				"kratix.io/dry-run-owner":           "preview",
				"kratix.io/dry-run-owner-namespace": "ns-foo",
				"team":                              "blue",
				"kratix.io/project":                 "catalogue",
			}))
			Expect(input.GetAnnotations()).To(Equal(map[string]string{
				"kratix.io/dry-run-resource-name":      "service",
				"kratix.io/dry-run-resource-namespace": "production",
				"commit":                               "new",
				"pr":                                   "123",
			}))
		})
	})

	It("should write the object to a file", func() {
		Expect(subject.Run(ctx)).To(Succeed())

		_, err := os.Stat(params.GetObjectPath())
		Expect(err).NotTo(HaveOccurred())

		fileContent, err := os.ReadFile(params.GetObjectPath())
		Expect(err).NotTo(HaveOccurred())

		var object map[string]interface{}
		err = yaml.Unmarshal(fileContent, &object)
		Expect(err).NotTo(HaveOccurred())

		Expect(object["apiVersion"]).To(Equal("group/version"))
		Expect(object["kind"]).To(Equal("TheKind"))
		Expect(object["metadata"].(map[string]interface{})["name"]).To(Equal("name-foo"))
		Expect(object["metadata"].(map[string]interface{})["namespace"]).To(Equal("ns-foo"))
		Expect(object["spec"].(map[string]interface{})["test"]).To(Equal("bar"))

		outputContents, err := os.ReadFile(outputLog.Name())
		Expect(err).NotTo(HaveOccurred())
		Expect(string(outputContents)).To(SatisfyAll(
			ContainSubstring("Object file written to"),
			ContainSubstring("apiVersion: group/version"),
		))
	})
})

func newUnstructured(namespace, name string) *unstructured.Unstructured {
	return &unstructured.Unstructured{
		Object: map[string]interface{}{
			"apiVersion": "group/version",
			"kind":       "TheKind",
			"metadata": map[string]interface{}{
				"namespace": namespace,
				"name":      name,
			},
			"spec": map[string]interface{}{
				"test": "bar",
			},
		},
	}
}
