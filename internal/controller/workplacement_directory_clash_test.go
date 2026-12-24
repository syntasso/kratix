package controller_test

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	platformv1 "github.com/syntasso/kratix/api/v1"
	"github.com/syntasso/kratix/api/v1alpha1"
	"github.com/syntasso/kratix/internal/controller"
	"github.com/syntasso/kratix/internal/controller/controllerfakes"
	"github.com/syntasso/kratix/lib/delivery"
	"github.com/syntasso/kratix/lib/steps"
	"github.com/syntasso/kratix/lib/writers"
	"github.com/syntasso/kratix/lib/writers/writersfakes"
	worklib "github.com/syntasso/kratix/work-creator/lib"
)

// See https://github.com/syntasso/kratix/issues/1089. The Works come from the code
// that writes them in production, and the Scheduler makes the WorkPlacements.
var _ = Describe("requests with the same name in different namespaces", func() {
	const (
		promiseName       = "database"
		requestName       = "example"
		pipelineNamespace = "shared"
	)

	type stateStore struct {
		writer writers.StateStoreWriter
		files  func() map[string]string
	}

	var (
		ctx             context.Context
		repositoryCache *controllerfakes.FakeRepositoryCache
		scheduler       *controller.Scheduler
		reconciler      *controller.WorkPlacementReconciler
		delivered       *failingWriter
	)

	BeforeEach(func() {
		ctx = context.Background()
		repositoryCache = &controllerfakes.FakeRepositoryCache{}
		scheduler = &controller.Scheduler{
			Client: fakeK8sClient, Log: ctrl.Log, EventRecorder: events.NewFakeRecorder(1024),
		}
		reconciler = &controller.WorkPlacementReconciler{
			Client:          fakeK8sClient,
			APIReader:       fakeK8sClient,
			Log:             ctrl.Log,
			VersionCache:    map[string]string{},
			EventRecorder:   events.NewFakeRecorder(1024),
			RepositoryCache: repositoryCache,
		}
	})

	gitStore := func() stateStore {
		GinkgoHelper()
		const remoteURL = "https://kratix.test/state.git"
		bare := newLocalGitRemote(remoteURL)
		writer, err := writers.NewGitWriter(ctrl.Log, v1alpha1.GitStateStoreSpec{
			StateStoreCoreFields: v1alpha1.StateStoreCoreFields{
				SecretRef: &corev1.SecretReference{Name: "git-credentials", Namespace: "default"},
			},
			URL:        remoteURL,
			Branch:     "main",
			AuthMethod: v1alpha1.BasicAuthMethod,
			GitAuthor:  v1alpha1.GitAuthor{Name: "kratix", Email: "kratix@example.com"},
		}, "", map[string][]byte{"username": []byte("u"), "password": []byte("p")})
		Expect(err).NotTo(HaveOccurred())
		_, err = writer.Init("main")
		Expect(err).NotTo(HaveOccurred())
		return stateStore{writer: writer, files: func() map[string]string {
			files := map[string]string{}
			for _, file := range gitFiles(bare) {
				if file != "seed.txt" {
					files[file] = gitOutput(bare, "show", "main:"+file)
				}
			}
			return files
		}}
	}

	bucketStore := func() stateStore {
		GinkgoHelper()
		bucket := newFakeBucket()
		writer, err := writers.NewS3Writer(ctrl.Log, v1alpha1.BucketStateStoreSpec{
			Endpoint: bucket.endpoint, Insecure: true, BucketName: "kratix", AuthMethod: writers.AuthMethodAccessKey,
		}, "", map[string][]byte{"accessKeyID": []byte("a"), "secretAccessKey": []byte("s")})
		Expect(err).NotTo(HaveOccurred())
		return stateStore{writer: writer, files: func() map[string]string {
			files := map[string]string{}
			for _, key := range bucket.keys() {
				files[key] = string(bucket.objects[key])
			}
			return files
		}}
	}

	useStore := func(store stateStore, filepathMode string) {
		GinkgoHelper()
		Expect(fakeK8sClient.Create(ctx, &v1alpha1.GitStateStore{ObjectMeta: metav1.ObjectMeta{Name: "store"}})).To(Succeed())
		Expect(fakeK8sClient.Create(ctx, &v1alpha1.Destination{
			ObjectMeta: metav1.ObjectMeta{Name: "worker"},
			Spec: v1alpha1.DestinationSpec{
				Path:          "dest",
				Filepath:      v1alpha1.Filepath{Mode: filepathMode},
				StateStoreRef: &v1alpha1.StateStoreReference{Kind: "GitStateStore", Name: "store"},
			},
		})).To(Succeed())
		delivered = &failingWriter{Writer: delivery.Direct(store.writer)}
		repositoryCache.GetRepositoryByTypeAndNameReturns(&controller.Repository{Writer: delivered}, nil)
	}

	// pipelineWork runs the work creator as a request's pipeline does. worksNamespace is where the
	// pipeline runs, and the resource namespace is only passed when a pipeline namespace is configured.
	pipelineWork := func(requestNamespace, worksNamespace string) {
		GinkgoHelper()
		root := GinkgoT().TempDir()
		for _, dir := range []string{"input", "metadata", "kratix-system"} {
			Expect(os.Mkdir(filepath.Join(root, dir), 0o755)).To(Succeed())
		}
		manifest := fmt.Sprintf("apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: example\n  namespace: %s\n", requestNamespace)
		Expect(os.WriteFile(filepath.Join(root, "input", requestNamespace+".yaml"), []byte(manifest), 0o644)).To(Succeed())

		resourceNamespace := ""
		if worksNamespace != requestNamespace {
			resourceNamespace = requestNamespace
		}
		workCreator := worklib.WorkCreator{K8sClient: fakeK8sClient}
		Expect(workCreator.Execute(worklib.ExecuteOptions{
			WorkloadsDirectory:         filepath.Join(root, "input"),
			MetadataDirectory:          filepath.Join(root, "metadata"),
			PromiseSchedulingDirectory: filepath.Join(root, "kratix-system"),
			PromiseName:                promiseName,
			Namespace:                  worksNamespace,
			ResourceName:               requestName,
			ResourceNamespace:          resourceNamespace,
			WorkflowType:               string(v1alpha1.WorkflowTypeResource),
			PipelineName:               "configure",
		})).To(Succeed())
	}

	sharedPipelineWork := func(requestNamespace string) { pipelineWork(requestNamespace, pipelineNamespace) }

	// manifestsStepWork writes the Work of a v1 Promise's manifests step.
	manifestsStepWork := func(requestNamespace string) {
		GinkgoHelper()
		promise := &v1alpha1.Promise{}
		Expect(convertPromiseFromV1(&platformv1.Promise{
			ObjectMeta: metav1.ObjectMeta{Name: promiseName},
			Spec: platformv1.PromiseSpec{Resource: platformv1.StepsSpec{
				StepDefaults: &platformv1.StepDefaults{Pipeline: &platformv1.PipelineDefaults{Namespace: pipelineNamespace}},
				Steps: []platformv1.Step{{ID: "configure", Manifests: []runtime.RawExtension{{
					Raw: []byte(`{"apiVersion":"v1","kind":"Namespace","metadata":{"name":"databases"}}`),
				}}}},
			}},
		}, promise)).To(Succeed())
		workflowSteps, err := steps.BuildWorkflowSteps(promise, "", v1alpha1.WorkflowTypeResource)
		Expect(err).NotTo(HaveOccurred())

		request := &unstructured.Unstructured{}
		request.SetAPIVersion("acme.org/v1")
		request.SetKind("Database")
		request.SetName(requestName)
		request.SetNamespace(requestNamespace)
		desired, err := steps.GenerateDesiredState(workflowSteps, request, steps.Observed{}, v1alpha1.WorkflowActionConfigure, time.Now())
		Expect(err).NotTo(HaveOccurred())
		Expect(desired.Objects).To(HaveLen(1))
		Expect(fakeK8sClient.Create(ctx, desired.Objects[0])).To(Succeed())
	}

	// scheduleRequest writes the request's Work and has the Scheduler make its WorkPlacement.
	scheduleRequest := func(requestNamespace string, writeWork func(string)) *v1alpha1.WorkPlacement {
		GinkgoHelper()
		existing := &v1alpha1.WorkList{}
		Expect(fakeK8sClient.List(ctx, existing)).To(Succeed())
		writeWork(requestNamespace)

		works := &v1alpha1.WorkList{}
		Expect(fakeK8sClient.List(ctx, works)).To(Succeed())
		added := slices.DeleteFunc(works.Items, func(work v1alpha1.Work) bool {
			return slices.ContainsFunc(existing.Items, func(old v1alpha1.Work) bool {
				return old.Name == work.Name && old.Namespace == work.Namespace
			})
		})
		Expect(added).To(HaveLen(1), "each request has its own Work")
		_, err := scheduler.ReconcileWork(ctx, &added[0])
		Expect(err).NotTo(HaveOccurred())

		placements := &v1alpha1.WorkPlacementList{}
		Expect(fakeK8sClient.List(ctx, placements, client.InNamespace(added[0].Namespace),
			client.MatchingLabels{"kratix.io/work": added[0].Name})).To(Succeed())
		Expect(placements.Items).To(HaveLen(1))
		return &placements.Items[0]
	}

	deliverRequest := func(requestNamespace string, writeWork func(string)) *v1alpha1.WorkPlacement {
		GinkgoHelper()
		workPlacement := scheduleRequest(requestNamespace, writeWork)
		_, err := t.reconcileUntilCompletion(reconciler, workPlacement)
		Expect(err).NotTo(HaveOccurred())
		return workPlacement
	}

	reconcileOnce := func(workPlacement *v1alpha1.WorkPlacement) {
		GinkgoHelper()
		_, err := reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(workPlacement)})
		Expect(err).NotTo(HaveOccurred())
	}

	expectReleased := func(workPlacement *v1alpha1.WorkPlacement) {
		GinkgoHelper()
		err := fakeK8sClient.Get(ctx, client.ObjectKeyFromObject(workPlacement), &v1alpha1.WorkPlacement{})
		Expect(apierrors.IsNotFound(err)).To(BeTrue(), "the WorkPlacement should be gone")
	}

	deleteRequest := func(workPlacement *v1alpha1.WorkPlacement) {
		GinkgoHelper()
		Expect(fakeK8sClient.Delete(ctx, workPlacement)).To(Succeed())
		_, err := t.reconcileUntilCompletion(reconciler, workPlacement)
		Expect(err).NotTo(HaveOccurred())
	}

	allContent := func(files map[string]string) string {
		return strings.Join(slices.Collect(maps.Values(files)), "\n---\n")
	}

	It("keeps both requests' content when filepath mode is aggregatedYAML", func() {
		store := gitStore()
		useStore(store, v1alpha1.FilepathModeAggregatedYAML)

		deliverRequest("team-a", sharedPipelineWork)
		deliverRequest("team-b", sharedPipelineWork)

		Expect(allContent(store.files())).To(And(
			ContainSubstring("namespace: team-a"), ContainSubstring("namespace: team-b")))
	})

	const sharedDir = "dest/resources/shared/database/example/configure/5058f/"

	DescribeTable("deleting one request leaves only the other's files",
		func(newStore func() stateStore, deleted, survivor string) {
			store := newStore()
			useStore(store, v1alpha1.FilepathModeNestedByMetadata)
			requests := map[string]*v1alpha1.WorkPlacement{
				"team-a": deliverRequest("team-a", sharedPipelineWork),
				"team-b": deliverRequest("team-b", sharedPipelineWork),
			}

			deleteRequest(requests[deleted])

			Expect(store.files()).To(HaveLen(1))
			Expect(store.files()).To(HaveKeyWithValue(sharedDir+survivor+".yaml", ContainSubstring("namespace: "+survivor)))
			expectReleased(requests[deleted])
		},
		Entry("in git, when the other wrote last", gitStore, "team-a", "team-b"),
		Entry("in git, when the deleted one wrote last", gitStore, "team-b", "team-a"),
		Entry("in a bucket, when the other wrote last", bucketStore, "team-a", "team-b"),
		Entry("in a bucket, when the deleted one wrote last", bucketStore, "team-b", "team-a"),
	)

	It("leaves the other request's files when a v1 manifests step wrote them", func() {
		store := gitStore()
		useStore(store, v1alpha1.FilepathModeNestedByMetadata)
		teamA := deliverRequest("team-a", manifestsStepWork)
		deliverRequest("team-b", manifestsStepWork)

		deleteRequest(teamA)

		Expect(store.files()).To(HaveKeyWithValue(sharedDir+"configure.yaml", ContainSubstring("name: databases")))
		expectReleased(teamA)
	})

	DescribeTable("deleting both requests empties the directory",
		func(newStore func() stateStore) {
			store := newStore()
			useStore(store, v1alpha1.FilepathModeNestedByMetadata)
			teamA := deliverRequest("team-a", sharedPipelineWork)
			teamB := deliverRequest("team-b", sharedPipelineWork)

			deleteRequest(teamB)
			deleteRequest(teamA)

			Expect(store.files()).To(BeEmpty())
			expectReleased(teamA)
			expectReleased(teamB)
		},
		Entry("in git", gitStore),
		Entry("in a bucket", bucketStore),
	)

	It("leaves the oldest request's files when several still use the directory", func() {
		store := bucketStore()
		useStore(store, v1alpha1.FilepathModeNestedByMetadata)
		age := func(workPlacement *v1alpha1.WorkPlacement, created time.Time) {
			Expect(fakeK8sClient.Get(ctx, client.ObjectKeyFromObject(workPlacement), workPlacement)).To(Succeed())
			workPlacement.CreationTimestamp = metav1.NewTime(created)
			Expect(fakeK8sClient.Update(ctx, workPlacement)).To(Succeed())
		}
		age(deliverRequest("team-a", sharedPipelineWork), time.Unix(2000, 0))
		age(deliverRequest("team-b", sharedPipelineWork), time.Unix(1000, 0))
		teamC := deliverRequest("team-c", sharedPipelineWork)

		deleteRequest(teamC)

		Expect(store.files()).To(HaveLen(1))
		Expect(store.files()).To(HaveKey(sharedDir + "team-b.yaml"))
	})

	It("empties the directory when the other request is being deleted but the cache has not caught up", func() {
		store := bucketStore()
		useStore(store, v1alpha1.FilepathModeNestedByMetadata)
		teamA := deliverRequest("team-a", sharedPipelineWork)
		teamB := deliverRequest("team-b", sharedPipelineWork)
		cached := &v1alpha1.WorkPlacement{}
		Expect(fakeK8sClient.Get(ctx, client.ObjectKeyFromObject(teamB), cached)).To(Succeed())
		Expect(fakeK8sClient.Delete(ctx, teamB)).To(Succeed())
		reconciler.Client = interceptor.NewClient(fakeK8sClient.(client.WithWatch), interceptor.Funcs{
			List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
				if err := c.List(ctx, list, opts...); err != nil {
					return err
				}
				placements := list.(*v1alpha1.WorkPlacementList)
				for i := range placements.Items {
					if placements.Items[i].Name == cached.Name {
						placements.Items[i] = *cached
					}
				}
				return nil
			},
		})

		deleteRequest(teamA)

		Expect(store.files()).To(BeEmpty())
	})

	It("empties the directory when the other request is on a different Destination", func() {
		store := bucketStore()
		useStore(store, v1alpha1.FilepathModeNestedByMetadata)
		teamA := deliverRequest("team-a", sharedPipelineWork)
		teamB := deliverRequest("team-b", sharedPipelineWork)
		Expect(fakeK8sClient.Get(ctx, client.ObjectKeyFromObject(teamB), teamB)).To(Succeed())
		teamB.Spec.TargetDestinationName = "another-worker"
		teamB.Labels[controller.TargetDestinationNameLabel] = "another-worker"
		Expect(fakeK8sClient.Update(ctx, teamB)).To(Succeed())

		deleteRequest(teamA)

		Expect(store.files()).To(BeEmpty())
	})

	It("keeps the deleted request until the other's files are written", func() {
		store := bucketStore()
		useStore(store, v1alpha1.FilepathModeNestedByMetadata)
		deliverRequest("team-a", sharedPipelineWork)
		teamB := deliverRequest("team-b", sharedPipelineWork)
		Expect(fakeK8sClient.Delete(ctx, teamB)).To(Succeed())

		delivered.failNext = errors.New("push refused")
		reconcileOnce(teamB)

		Expect(fakeK8sClient.Get(ctx, client.ObjectKeyFromObject(teamB), teamB)).To(Succeed())
		Expect(teamB.Finalizers).To(ContainElement("finalizers.workplacement.kratix.io/repo-cleanup"))
		Expect(store.files()).To(HaveKey(sharedDir + "team-b.yaml"))

		reconcileOnce(teamB)

		Expect(store.files()).To(HaveLen(1))
		Expect(store.files()).To(HaveKey(sharedDir + "team-a.yaml"))
		expectReleased(teamB)
	})

	When("files are delivered through pull requests", func() {
		var (
			pullRequests *fakePullRequestWriter
			teamA, teamB *v1alpha1.WorkPlacement
		)

		deliverAndMerge := func(requestNamespace string) *v1alpha1.WorkPlacement {
			GinkgoHelper()
			workPlacement := scheduleRequest(requestNamespace, sharedPipelineWork)
			reconcileOnce(workPlacement)
			pullRequests.merge(pullRequests.latest())
			reconcileOnce(workPlacement)
			return workPlacement
		}

		BeforeEach(func() {
			pullRequests = &fakePullRequestWriter{branch: map[string]string{}}
			useStore(stateStore{}, v1alpha1.FilepathModeNestedByMetadata)
			repositoryCache.GetRepositoryByTypeAndNameReturns(
				&controller.Repository{Writer: pullRequests, DeliveryMode: "pullRequest"}, nil)
			teamA = deliverAndMerge("team-a")
			teamB = deliverAndMerge("team-b")
			Expect(pullRequests.branch).To(HaveLen(1))
			Expect(pullRequests.branch).To(HaveKey(sharedDir + "team-b.yaml"))
		})

		It("opens no pull request when the directory already has the other's files", func() {
			opened := len(pullRequests.opened)
			Expect(fakeK8sClient.Delete(ctx, teamA)).To(Succeed())

			reconcileOnce(teamA)

			Expect(pullRequests.opened).To(HaveLen(opened))
			Expect(pullRequests.branch).To(HaveKey(sharedDir + "team-b.yaml"))
			expectReleased(teamA)
		})

		// team-b wrote last, so its removal proposes team-a's files. team-a is then deleted too, and
		// merging that proposal must not put team-a's files back.
		DescribeTable("leaves nothing behind when the other request is deleted before the removal is merged",
			func(merge func(restoringA, removal *fakePullRequest)) {
				Expect(fakeK8sClient.Delete(ctx, teamB)).To(Succeed())
				reconcileOnce(teamB)
				restoringA := pullRequests.latest()
				Expect(restoringA.add).To(HaveKey(sharedDir + "team-a.yaml"))

				Expect(fakeK8sClient.Delete(ctx, teamA)).To(Succeed())
				reconcileOnce(teamA)
				merge(restoringA, pullRequests.latest())

				for range 4 {
					reconcileOnce(teamB)
					reconcileOnce(teamA)
					for _, open := range pullRequests.stillOpen() {
						pullRequests.merge(open)
					}
				}

				Expect(pullRequests.branch).To(BeEmpty())
				expectReleased(teamA)
				expectReleased(teamB)
			},
			Entry("and nothing is merged until both are reconciled", func(_, _ *fakePullRequest) {}),
			Entry("and the older pull request is merged first", func(restoringA, removal *fakePullRequest) {
				pullRequests.merge(restoringA)
				pullRequests.merge(removal)
			}),
			Entry("and the older pull request is merged last", func(restoringA, removal *fakePullRequest) {
				pullRequests.merge(removal)
				pullRequests.merge(restoringA)
			}),
		)

		It("replaces the open removal when the other request's files change", func() {
			Expect(fakeK8sClient.Delete(ctx, teamB)).To(Succeed())
			reconcileOnce(teamB)
			outdated := pullRequests.latest()
			Expect(fakeK8sClient.Get(ctx, client.ObjectKeyFromObject(teamA), teamA)).To(Succeed())
			teamA.Spec.Workloads[0].Filepath = "renamed.yaml"
			Expect(fakeK8sClient.Update(ctx, teamA)).To(Succeed())

			reconcileOnce(teamB)

			Expect(outdated.state).To(Equal(delivery.Rejected))
			Expect(pullRequests.latest().add).To(HaveKey(sharedDir + "renamed.yaml"))
			Expect(pullRequests.stillOpen()).To(HaveLen(1))
		})

		It("keeps the same pull request open while nothing changes", func() {
			Expect(fakeK8sClient.Delete(ctx, teamB)).To(Succeed())
			reconcileOnce(teamB)
			opened := len(pullRequests.opened)

			reconcileOnce(teamB)
			reconcileOnce(teamB)

			Expect(pullRequests.opened).To(HaveLen(opened))
			Expect(pullRequests.stillOpen()).To(HaveLen(1))
		})
	})

	It("keeps today's path for requests whose pipelines run in their own namespace", func() {
		store := gitStore()
		useStore(store, v1alpha1.FilepathModeNestedByMetadata)
		inOwnNamespace := func(requestNamespace string) { pipelineWork(requestNamespace, requestNamespace) }

		deliverRequest("team-a", inOwnNamespace)
		deliverRequest("team-b", inOwnNamespace)

		files := store.files()
		Expect(files).To(HaveLen(2))
		for _, namespace := range []string{"team-a", "team-b"} {
			Expect(files).To(HaveKeyWithValue(
				path.Join("dest/resources", namespace, "database/example/configure/5058f", namespace+".yaml"),
				ContainSubstring("namespace: "+namespace)))
		}
	})
})

// failingWriter refuses one delivery when failNext is set.
type failingWriter struct {
	delivery.Writer
	failNext error
}

func (f *failingWriter) Deliver(ctx context.Context, target delivery.Target, create []v1alpha1.Workload, remove []string) (delivery.Result, error) {
	if err := f.failNext; err != nil {
		f.failNext = nil
		return delivery.Result{}, err
	}
	return f.Writer.Deliver(ctx, target, create, remove)
}

type fakePullRequest struct {
	add    map[string]string
	remove []string
	state  delivery.Outcome
}

// fakePullRequestWriter proposes each delivery as a diff against branch, and only merge applies it.
// Merging applies the diff as it was when opened, as git does when the changes do not conflict.
type fakePullRequestWriter struct {
	writersfakes.FakeStateStoreWriter
	branch map[string]string
	opened []*fakePullRequest
}

func (f *fakePullRequestWriter) Deliver(_ context.Context, target delivery.Target, create []v1alpha1.Workload, _ []string) (delivery.Result, error) {
	if target.Supersedes != "" {
		index, err := strconv.Atoi(target.Supersedes)
		if err != nil {
			return delivery.Result{}, err
		}
		if f.opened[index].state == delivery.Delivered {
			return delivery.Result{}, errors.New("already merged")
		}
		f.opened[index].state = delivery.Rejected
	}

	proposed := &fakePullRequest{add: map[string]string{}, state: delivery.Pending}
	wanted := map[string]bool{}
	for _, workload := range create {
		file := target.Dir + workload.Filepath
		wanted[file] = true
		if f.branch[file] != workload.Content {
			proposed.add[file] = workload.Content
		}
	}
	for file := range f.branch {
		if strings.HasPrefix(file, target.Dir) && !wanted[file] {
			proposed.remove = append(proposed.remove, file)
		}
	}
	if len(proposed.add) == 0 && len(proposed.remove) == 0 {
		return delivery.Result{Outcome: delivery.Delivered}, nil
	}
	f.opened = append(f.opened, proposed)
	return delivery.Result{Outcome: delivery.Pending, Receipt: strconv.Itoa(len(f.opened) - 1)}, nil
}

func (f *fakePullRequestWriter) Check(_ context.Context, receipt string) (delivery.Result, error) {
	index, err := strconv.Atoi(receipt)
	if err != nil {
		return delivery.Result{}, err
	}
	result := delivery.Result{Outcome: f.opened[index].state}
	if result.Outcome == delivery.Pending {
		result.Receipt = receipt
	}
	return result, nil
}

func (f *fakePullRequestWriter) WriteCanary(context.Context, string, []v1alpha1.Workload) (bool, error) {
	return false, nil
}

func (f *fakePullRequestWriter) RemoveCanary(context.Context, string, []string) error { return nil }

func (f *fakePullRequestWriter) latest() *fakePullRequest { return f.opened[len(f.opened)-1] }

func (f *fakePullRequestWriter) stillOpen() []*fakePullRequest {
	return slices.DeleteFunc(slices.Clone(f.opened), func(pr *fakePullRequest) bool { return pr.state != delivery.Pending })
}

// merge does nothing to a pull request that Kratix has already closed.
func (f *fakePullRequestWriter) merge(pr *fakePullRequest) {
	if pr.state != delivery.Pending {
		return
	}
	pr.state = delivery.Delivered
	maps.Copy(f.branch, pr.add)
	for _, file := range pr.remove {
		delete(f.branch, file)
	}
}
