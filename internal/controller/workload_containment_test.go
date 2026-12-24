package controller_test

import (
	"context"
	"fmt"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/syntasso/kratix/api/v1alpha1"
	"github.com/syntasso/kratix/internal/controller"
	"github.com/syntasso/kratix/internal/controller/controllerfakes"
	"github.com/syntasso/kratix/lib/compression"
	"github.com/syntasso/kratix/lib/delivery"
	"github.com/syntasso/kratix/lib/writers/writersfakes"
	"k8s.io/client-go/tools/events"
)

// These specs check that the WorkPlacement controller keeps the files it writes
// and the files it deletes within the Destination directory.
var _ = Describe("WorkPlacement path containment", func() {
	var (
		containmentCtx context.Context
		fakeWriter     *writersfakes.FakeStateStoreWriter
		recorder       *recordingWriter
		cache          *controllerfakes.FakeRepositoryCache
		reconciler     *controller.WorkPlacementReconciler
		destination    v1alpha1.Destination
		workPlacement  v1alpha1.WorkPlacement
	)

	compress := func(s string) string {
		GinkgoHelper()
		out, err := compression.CompressContent([]byte(s))
		Expect(err).NotTo(HaveOccurred())
		return string(out)
	}

	deliveredRemovals := func() []deliverCall {
		var found []deliverCall
		for _, call := range recorder.delivered {
			if call.target.Removing {
				found = append(found, call)
			}
		}
		return found
	}

	BeforeEach(func() {
		containmentCtx = context.Background()
		fakeWriter = &writersfakes.FakeStateStoreWriter{}
		recorder = &recordingWriter{Writer: delivery.Direct(fakeWriter)}
		cache = &controllerfakes.FakeRepositoryCache{}
		cache.GetRepositoryByTypeAndNameReturns(&controller.Repository{Writer: recorder}, nil)
		reconciler = &controller.WorkPlacementReconciler{
			Client:          fakeK8sClient,
			APIReader:       fakeK8sClient,
			Log:             ctrl.Log,
			VersionCache:    make(map[string]string),
			EventRecorder:   events.NewFakeRecorder(1024),
			RepositoryCache: cache,
		}

		Expect(fakeK8sClient.Create(containmentCtx, &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: "containment-secret", Namespace: "default"},
			Data:       map[string][]byte{"accessKeyID": []byte("a"), "secretAccessKey": []byte("s")},
		})).To(Succeed())
		Expect(fakeK8sClient.Create(containmentCtx, &v1alpha1.BucketStateStore{
			ObjectMeta: metav1.ObjectMeta{Name: "containment-store"},
			Spec: v1alpha1.BucketStateStoreSpec{
				BucketName: "bucket",
				Endpoint:   "localhost:9000",
				StateStoreCoreFields: v1alpha1.StateStoreCoreFields{
					SecretRef: &corev1.SecretReference{Name: "containment-secret", Namespace: "default"},
				},
			},
		})).To(Succeed())

		destination = v1alpha1.Destination{
			ObjectMeta: metav1.ObjectMeta{Name: "test-destination"},
			Spec: v1alpha1.DestinationSpec{
				Filepath:      v1alpha1.Filepath{Mode: v1alpha1.FilepathModeNone},
				StateStoreRef: &v1alpha1.StateStoreReference{Kind: "BucketStateStore", Name: "containment-store"},
				Path:          "test-path",
			},
		}
		Expect(fakeK8sClient.Create(containmentCtx, &destination)).To(Succeed())

		workPlacement = createWorkPlacement("containment-wp", []v1alpha1.Workload{
			{Filepath: "fruit.yaml", Content: compress("{a: b}")},
		})
	})

	writeError := func() error {
		GinkgoHelper()
		Expect(fakeK8sClient.Create(containmentCtx, &workPlacement)).To(Succeed())
		_, err := t.reconcileUntilCompletion(reconciler, &workPlacement)
		return err
	}

	Describe("writing workloads", func() {
		It("rejects a workload path that escapes the destination directory", func() {
			workPlacement.Spec.Workloads = []v1alpha1.Workload{{Filepath: "../other-destination/file.yaml", Content: compress("x")}}

			err := writeError()
			Expect(err).To(MatchError(ContainSubstring("outside the destination directory")))
			Expect(fakeWriter.UpdateFilesCallCount()).To(BeZero())
		})

		It("rejects a workload path within a .git directory", func() {
			workPlacement.Spec.Workloads = []v1alpha1.Workload{{Filepath: ".git/config", Content: compress("x")}}

			err := writeError()
			Expect(err).To(MatchError(ContainSubstring("outside the destination directory")))
			Expect(fakeWriter.UpdateFilesCallCount()).To(BeZero())
		})

		It("rejects a workload path within the managed .kratix directory", func() {
			workPlacement.Spec.Workloads = []v1alpha1.Workload{{Filepath: ".kratix/default-containment-wp.yaml", Content: compress("x")}}

			err := writeError()
			Expect(err).To(MatchError(ContainSubstring("outside the destination directory")))
			Expect(fakeWriter.UpdateFilesCallCount()).To(BeZero())
		})

		DescribeTable("rejects an identity field that is not a single path segment",
			func(set func(*v1alpha1.WorkPlacement)) {
				set(&workPlacement)

				err := writeError()
				Expect(err).To(MatchError(ContainSubstring("not a valid path segment")))
				Expect(fakeWriter.UpdateFilesCallCount()).To(BeZero())
			},
			Entry("resource name with a separator", func(wp *v1alpha1.WorkPlacement) { wp.Spec.ResourceName = "../evil" }),
			Entry("promise name with a separator", func(wp *v1alpha1.WorkPlacement) { wp.Spec.PromiseName = "a/b" }),
			Entry("workload group id with a separator", func(wp *v1alpha1.WorkPlacement) { wp.Spec.ID = "a/b" }),
		)

		It("writes a workload whose path stays within the destination directory", func() {
			err := writeError()
			Expect(err).NotTo(HaveOccurred())
			Expect(fakeWriter.UpdateFilesCallCount()).To(BeNumerically(">=", 1))
		})
	})

	Describe("removing workloads", func() {
		It("skips a state-file entry outside the destination and still completes cleanup", func() {
			Expect(fakeK8sClient.Create(containmentCtx, &workPlacement)).To(Succeed())
			_, err := t.reconcileUntilCompletion(reconciler, &workPlacement)
			Expect(err).NotTo(HaveOccurred())
			recorder.delivered = nil

			// A state file (for example from an older release) lists a path that
			// resolves outside the Destination directory alongside valid entries.
			fakeWriter.ReadFileReturns([]byte(fmt.Sprintf(`files:
- %s/fruit.yaml
- ../other-destination/stray.yaml
`, destination.Spec.Path)), nil)

			Expect(fakeK8sClient.Delete(containmentCtx, &workPlacement)).To(Succeed())
			_, err = t.reconcileUntilCompletion(reconciler, &workPlacement)
			Expect(err).NotTo(HaveOccurred())

			Expect(deliveredRemovals()).To(HaveLen(1))
			remove := deliveredRemovals()[0].remove
			Expect(remove).To(ContainElement(fmt.Sprintf("%s/fruit.yaml", destination.Spec.Path)))
			Expect(remove).NotTo(ContainElement("../other-destination/stray.yaml"))

			err = fakeK8sClient.Get(containmentCtx, client.ObjectKeyFromObject(&workPlacement), &v1alpha1.WorkPlacement{})
			Expect(apierrors.IsNotFound(err)).To(BeTrue(), "work placement should be gone")
		})
	})

})
