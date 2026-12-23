package steps_test

import (
	"encoding/json"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	platformv1 "github.com/syntasso/kratix/api/v1"
	platformv1alpha1 "github.com/syntasso/kratix/api/v1alpha1"
	"github.com/syntasso/kratix/lib/steps"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

var _ = Describe("GenerateDesiredState to configure", func() {
	var resourceSteps steps.WorkflowSteps

	BeforeEach(func() {
		var err error
		resourceSteps, err = steps.BuildWorkflowSteps(storedPromise(dbStep("acme/provision:1.0")), "v1.2.0", platformv1alpha1.WorkflowTypeResource)
		Expect(err).NotTo(HaveOccurred())
	})

	generateDesiredState := func(g steps.WorkflowSteps, rr *unstructured.Unstructured, jobs ...batchv1.Job) []client.Object {
		desiredState, err := steps.GenerateDesiredState(g, rr, steps.Observed{Jobs: jobs}, platformv1alpha1.WorkflowActionConfigure, time.Now())
		Expect(err).NotTo(HaveOccurred())
		return desiredState.Objects
	}

	jobOf := func(objects []client.Object) *batchv1.Job {
		Expect(objects).NotTo(BeEmpty())
		job, ok := objects[len(objects)-1].(*batchv1.Job)
		Expect(ok).To(BeTrue(), "the last object should be the Job")
		return job
	}

	jobNameFor := func(g steps.WorkflowSteps, rr *unstructured.Unstructured) string {
		return jobOf(generateDesiredState(g, rr)).Name
	}

	Describe("when no Job of the step has been observed", func() {
		It("creates the step's shared objects and then its Job", func() {
			rr := request("my-db", map[string]any{"size": "small"})
			objects := generateDesiredState(resourceSteps, rr)

			job := jobOf(objects)
			Expect(job.Name).To(MatchRegexp(`^my-db-db-[0-9a-f]{10}$`))
			Expect(job.Namespace).To(Equal("default"))
			Expect(job.Labels).To(HaveKeyWithValue(steps.StepLabel, "db"))
			Expect(job.Labels).To(HaveKeyWithValue(platformv1alpha1.PromiseNameLabel, "database"))
			Expect(job.Labels).To(HaveKeyWithValue(platformv1alpha1.ResourceNameLabel, "my-db"))
			Expect(job.OwnerReferences).To(ContainElement(HaveField("UID", BeEquivalentTo("request-uid"))))

			var initImages []string
			for _, c := range job.Spec.Template.Spec.InitContainers {
				initImages = append(initImages, c.Image)
			}
			Expect(initImages).To(ContainElement("acme/provision:1.0"))
			Expect(job.Spec.Template.Spec.Containers[0].Env).To(ContainElement(corev1.EnvVar{Name: "IS_LAST_PIPELINE", Value: "false"}))

			shared := objects[:len(objects)-1]
			Expect(shared).To(ContainElement(BeAssignableToTypeOf(&corev1.ServiceAccount{})))
			Expect(shared).To(ContainElement(BeAssignableToTypeOf(&corev1.ConfigMap{})))
			for _, obj := range shared {
				Expect(obj).NotTo(BeAssignableToTypeOf(&batchv1.Job{}))
			}
		})
	})

	It("runs the step's whole pipeline spec, with the step's labels and annotations", func() {
		step := dbStep("acme/provision:1.0")
		step.Pipeline.Metadata = &platformv1.PipelineMetadata{
			Labels:      map[string]string{"cost-centre": "platform"},
			Annotations: map[string]string{"owner": "team-db"},
		}
		step.Pipeline.Configure.NodeSelector = map[string]string{"pool": "pipelines"}
		step.Pipeline.Configure.Containers[0].Env = []corev1.EnvVar{{Name: "REGION", Value: "eu"}}
		g, err := steps.BuildWorkflowSteps(storedPromise(step), "v1.2.0", platformv1alpha1.WorkflowTypeResource)
		Expect(err).NotTo(HaveOccurred())

		job := jobOf(generateDesiredState(g, request("my-db", map[string]any{"size": "small"})))

		Expect(job.Labels).To(HaveKeyWithValue("cost-centre", "platform"))
		Expect(job.Spec.Template.Annotations).To(HaveKeyWithValue("owner", "team-db"))
		Expect(job.Spec.Template.Spec.NodeSelector).To(HaveKeyWithValue("pool", "pipelines"))
		var provision corev1.Container
		for _, c := range job.Spec.Template.Spec.InitContainers {
			if c.Name == "provision" {
				provision = c
			}
		}
		Expect(provision.Env).To(ContainElement(corev1.EnvVar{Name: "REGION", Value: "eu"}))
	})

	DescribeTable("what to create for the step, given the Jobs observed",
		func(observedSpec map[string]any, createsJob bool) {
			var observed []batchv1.Job
			if observedSpec != nil {
				observed = append(observed, *jobOf(generateDesiredState(resourceSteps, request("my-db", observedSpec))))
			}

			objects := generateDesiredState(resourceSteps, request("my-db", map[string]any{"size": "large"}), observed...)

			if !createsJob {
				Expect(objects).To(BeEmpty())
				return
			}
			Expect(len(objects)).To(BeNumerically(">", 1))
			Expect(jobOf(objects).Name).To(MatchRegexp(`^my-db-db-[0-9a-f]{10}$`))
			for _, older := range observed {
				Expect(jobOf(objects).Name).NotTo(Equal(older.Name))
			}
		},
		Entry("no Jobs: shared objects and the Job", nil, true),
		Entry("the Job for this input: nothing", map[string]any{"size": "large"}, false),
	)

	Describe("when an older Job of the step is observed", func() {
		var olderJob *batchv1.Job
		var largeRequest *unstructured.Unstructured

		BeforeEach(func() {
			olderJob = jobOf(generateDesiredState(resourceSteps, request("my-db", map[string]any{"size": "small"})))
			largeRequest = request("my-db", map[string]any{"size": "large"})
		})

		It("waits while the older Job is still running, and marks the step Pending", func() {
			desiredState, err := steps.GenerateDesiredState(resourceSteps, largeRequest, steps.Observed{Jobs: []batchv1.Job{*olderJob}}, platformv1alpha1.WorkflowActionConfigure, time.Now())
			Expect(err).NotTo(HaveOccurred())

			Expect(desiredState.Objects).To(BeEmpty())
			Expect(desiredState.Steps).To(HaveLen(1))
			Expect(desiredState.Steps[0].Phase).To(Equal(platformv1alpha1.StepPhasePending))
			Expect(desiredState.Steps[0].Pipeline.Job).To(Equal(jobNameFor(resourceSteps, largeRequest)))
		})

		It("creates the new Job once the older Job has completed, and keeps the older Job", func() {
			olderJob.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}}

			desiredState, err := steps.GenerateDesiredState(resourceSteps, largeRequest, steps.Observed{Jobs: []batchv1.Job{*olderJob}}, platformv1alpha1.WorkflowActionConfigure, time.Now())
			Expect(err).NotTo(HaveOccurred())

			Expect(jobOf(desiredState.Objects).Name).To(Equal(jobNameFor(resourceSteps, largeRequest)))
			Expect(desiredState.Objects).NotTo(ContainElement(HaveField("ObjectMeta.Name", olderJob.Name)))
			Expect(desiredState.Steps[0].Phase).To(Equal(platformv1alpha1.StepPhaseRunning))
		})

		It("creates the new Job once the older Job has failed", func() {
			olderJob.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobFailed, Status: corev1.ConditionTrue}}

			desiredState, err := steps.GenerateDesiredState(resourceSteps, largeRequest, steps.Observed{Jobs: []batchv1.Job{*olderJob}}, platformv1alpha1.WorkflowActionConfigure, time.Now())
			Expect(err).NotTo(HaveOccurred())

			Expect(jobOf(desiredState.Objects).Name).To(Equal(jobNameFor(resourceSteps, largeRequest)))
			Expect(desiredState.Steps[0].Phase).To(Equal(platformv1alpha1.StepPhaseRunning))
		})

		Describe("and the input goes back to what the older Job ran", func() {
			var newerJob *batchv1.Job
			var smallRequest *unstructured.Unstructured
			start := time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC)

			complete := func(job *batchv1.Job) {
				job.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}}
			}
			generate := func(jobs ...batchv1.Job) steps.DesiredState {
				desiredState, err := steps.GenerateDesiredState(resourceSteps, smallRequest, steps.Observed{Jobs: jobs}, platformv1alpha1.WorkflowActionConfigure, start)
				Expect(err).NotTo(HaveOccurred())
				return desiredState
			}

			BeforeEach(func() {
				smallRequest = request("my-db", map[string]any{"size": "small"})
				newerJob = jobOf(generateDesiredState(resourceSteps, largeRequest))
				olderJob.CreationTimestamp = metav1.NewTime(start)
				newerJob.CreationTimestamp = metav1.NewTime(start.Add(time.Minute))
				complete(olderJob)
				complete(newerJob)
			})

			It("runs the step again as a new Job", func() {
				desiredState := generate(*olderJob, *newerJob)

				Expect(jobOf(desiredState.Objects).Name).To(Equal(olderJob.Name + "-2"))
				Expect(desiredState.Steps[0].Phase).To(Equal(platformv1alpha1.StepPhaseRunning))
				Expect(desiredState.Steps[0].Pipeline.Job).To(Equal(olderJob.Name + "-2"))
			})

			It("waits while the newer Job is still running", func() {
				newerJob.Status.Conditions = nil

				desiredState := generate(*olderJob, *newerJob)

				Expect(desiredState.Objects).To(BeEmpty())
				Expect(desiredState.Steps[0].Phase).To(Equal(platformv1alpha1.StepPhasePending))
			})

			It("follows the new Job until it finishes, even once the older Jobs are gone", func() {
				rerun := jobOf(generate(*olderJob, *newerJob).Objects)
				rerun.CreationTimestamp = metav1.NewTime(start.Add(2 * time.Minute))

				for _, jobs := range [][]batchv1.Job{{*olderJob, *newerJob, *rerun}, {*rerun}} {
					desiredState := generate(jobs...)
					Expect(desiredState.Objects).To(BeEmpty())
					Expect(desiredState.Steps[0].Phase).To(Equal(platformv1alpha1.StepPhaseRunning))
					Expect(desiredState.Steps[0].Pipeline.Job).To(Equal(rerun.Name))
				}

				complete(rerun)
				succeeded := generate(*olderJob, *newerJob, *rerun)
				Expect(succeeded.Objects).To(BeEmpty())
				Expect(succeeded.Steps[0].Phase).To(Equal(platformv1alpha1.StepPhaseSucceeded))

				setStepStatus(smallRequest, succeeded.Steps)
				Expect(generate().Steps[0].Pipeline.Job).To(Equal(rerun.Name))
			})

			It("runs a third time under another name", func() {
				rerun := jobOf(generate(*olderJob, *newerJob).Objects)
				rerun.CreationTimestamp = metav1.NewTime(start.Add(2 * time.Minute))
				complete(rerun)
				newerJob.CreationTimestamp = metav1.NewTime(start.Add(3 * time.Minute))

				Expect(jobOf(generate(*olderJob, *newerJob, *rerun).Objects).Name).To(Equal(olderJob.Name + "-3"))
			})

			It("keeps the new Job's name within 63 characters", func() {
				longName := "a-very-long-request-name-that-goes-on-and-on-and-on-and-on"
				smallRequest = request(longName, map[string]any{"size": "small"})
				older := jobOf(generateDesiredState(resourceSteps, smallRequest))
				newer := jobOf(generateDesiredState(resourceSteps, request(longName, map[string]any{"size": "large"})))
				newer.CreationTimestamp = metav1.NewTime(start.Add(time.Minute))
				older.CreationTimestamp = metav1.NewTime(start)
				complete(older)
				complete(newer)

				Expect(jobOf(generate(*older, *newer).Objects).Name).To(SatisfyAll(
					MatchRegexp(`-[0-9a-f]{10}-2$`), HaveLen(63), Not(Equal(older.Name)),
				))
			})
		})

		It("does not wait for a running Job of another step", func() {
			olderJob.Labels[steps.StepLabel] = "cache"

			desiredState, err := steps.GenerateDesiredState(resourceSteps, largeRequest, steps.Observed{Jobs: []batchv1.Job{*olderJob}}, platformv1alpha1.WorkflowActionConfigure, time.Now())
			Expect(err).NotTo(HaveOccurred())

			Expect(jobOf(desiredState.Objects).Name).To(Equal(jobNameFor(resourceSteps, largeRequest)))
			Expect(desiredState.Steps[0].Phase).To(Equal(platformv1alpha1.StepPhaseRunning))
		})
	})

	Describe("Job name", func() {
		It("is the same for the same request spec and step", func() {
			Expect(jobNameFor(resourceSteps, request("my-db", map[string]any{"size": "small"}))).
				To(Equal(jobNameFor(resourceSteps, request("my-db", map[string]any{"size": "small"}))))
		})

		It("changes when the request spec changes", func() {
			Expect(jobNameFor(resourceSteps, request("my-db", map[string]any{"size": "small"}))).
				NotTo(Equal(jobNameFor(resourceSteps, request("my-db", map[string]any{"size": "large"}))))
		})

		It("changes when the step changes", func() {
			changed, err := steps.BuildWorkflowSteps(storedPromise(dbStep("acme/provision:2.0")), "v1.2.0", platformv1alpha1.WorkflowTypeResource)
			Expect(err).NotTo(HaveOccurred())

			rr := request("my-db", map[string]any{"size": "small"})
			Expect(jobNameFor(resourceSteps, rr)).NotTo(Equal(jobNameFor(changed, rr)))
		})

		It("changes when the request's generation goes up", func() {
			rr := request("my-db", map[string]any{"size": "small"})
			rr.SetGeneration(1)
			before := jobNameFor(resourceSteps, rr)
			rr.SetGeneration(2)
			Expect(jobNameFor(resourceSteps, rr)).NotTo(Equal(before))
		})

		It("stays the same when only the status or labels change", func() {
			rr := request("my-db", map[string]any{"size": "small"})
			rr.SetGeneration(1)
			before := jobNameFor(resourceSteps, rr)

			rr.SetLabels(map[string]string{"team": "a"})
			rr.Object["status"] = map[string]any{"message": "hello"}
			Expect(jobNameFor(resourceSteps, rr)).To(Equal(before))
		})

		It("fits in 63 characters and keeps the whole hash for a long request name", func() {
			long := jobNameFor(resourceSteps, request("a-very-long-request-name-that-goes-on-and-on-and-on-and-on", map[string]any{"size": "small"}))

			Expect(len(long)).To(BeNumerically("<=", 63))
			Expect(long).To(MatchRegexp(`-[0-9a-f]{10}$`))
			Expect(long).To(MatchRegexp(`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`))
		})

		It("differs for two long request names that only differ after the shortened part", func() {
			spec := map[string]any{"size": "small"}
			first := jobNameFor(resourceSteps, request("a-very-long-team-database-name-for-the-payments-service-prod-1", spec))
			second := jobNameFor(resourceSteps, request("a-very-long-team-database-name-for-the-payments-service-prod-2", spec))

			Expect(first).NotTo(Equal(second))
		})

		It("differs for requests with the same name in different namespaces", func() {
			spec := map[string]any{"size": "small"}
			inTeamA := request("my-db", spec)
			inTeamA.SetNamespace("team-a")
			inTeamB := request("my-db", spec)
			inTeamB.SetNamespace("team-b")

			Expect(jobNameFor(resourceSteps, inTeamA)).NotTo(Equal(jobNameFor(resourceSteps, inTeamB)))
		})
	})

	Describe("step status", func() {
		var now time.Time

		BeforeEach(func() {
			now = time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC)
		})

		generateDesiredStateAt := func(rr *unstructured.Unstructured, at time.Time, jobs ...batchv1.Job) steps.DesiredState {
			desiredState, err := steps.GenerateDesiredState(resourceSteps, rr, steps.Observed{Jobs: jobs}, platformv1alpha1.WorkflowActionConfigure, at)
			Expect(err).NotTo(HaveOccurred())
			return desiredState
		}

		withCondition := func(job *batchv1.Job, condition batchv1.JobConditionType, message string) batchv1.Job {
			job.Status.Conditions = append(job.Status.Conditions, batchv1.JobCondition{
				Type: condition, Status: corev1.ConditionTrue, Message: message,
			})
			return *job
		}

		withSteps := func(rr *unstructured.Unstructured, entries ...platformv1alpha1.StepStatus) *unstructured.Unstructured {
			var list []any
			for _, entry := range entries {
				raw, err := json.Marshal(entry)
				Expect(err).NotTo(HaveOccurred())
				var m map[string]any
				Expect(json.Unmarshal(raw, &m)).To(Succeed())
				list = append(list, m)
			}
			Expect(unstructured.SetNestedSlice(rr.Object, list, "status", "kratix", "steps")).To(Succeed())
			return rr
		}

		spec := map[string]any{"size": "small"}

		type statusCase struct {
			job             func(name string) *batchv1.Job
			previous        func(hash, name string) *platformv1alpha1.StepStatus
			wantObjects     bool
			wantPhase       platformv1alpha1.StepPhase
			wantMessage     string
			wantTransitions bool
		}

		DescribeTable("the step's entry",
			func(c statusCase) {
				first := generateDesiredStateAt(request("my-db", spec), now.Add(-time.Hour))
				Expect(first.Steps).To(HaveLen(1))
				name, hash := first.Steps[0].Pipeline.Job, first.Steps[0].Hash

				rr := request("my-db", spec)
				if c.previous != nil {
					rr = withSteps(rr, *c.previous(hash, name))
				}
				var jobs []batchv1.Job
				if c.job != nil {
					jobs = append(jobs, *c.job(name))
				}

				desiredState := generateDesiredStateAt(rr, now, jobs...)

				if c.wantObjects {
					Expect(jobOf(desiredState.Objects).Name).To(Equal(name))
				} else {
					Expect(desiredState.Objects).To(BeEmpty())
				}
				Expect(desiredState.Steps).To(HaveLen(1))
				entry := desiredState.Steps[0]
				Expect(entry.ID).To(Equal("db"))
				Expect(entry.Hash).To(Equal(hash))
				Expect(entry.Pipeline.Job).To(Equal(name))
				Expect(entry.Phase).To(Equal(c.wantPhase))
				Expect(entry.Message).To(Equal(c.wantMessage))
				if c.wantTransitions {
					Expect(entry.LastTransitionTime.Time).To(BeTemporally("==", now))
				} else {
					Expect(entry.LastTransitionTime.Time).To(BeTemporally("==", now.Add(-time.Hour)))
				}
			},
			Entry("no status and no Job: objects, Running", statusCase{
				wantObjects: true, wantPhase: platformv1alpha1.StepPhaseRunning, wantTransitions: true,
			}),
			Entry("Job running: no objects, Running", statusCase{
				job:       func(name string) *batchv1.Job { return jobNamed(name) },
				wantPhase: platformv1alpha1.StepPhaseRunning, wantTransitions: true,
			}),
			Entry("Job complete: Succeeded", statusCase{
				job: func(name string) *batchv1.Job {
					job := withCondition(jobNamed(name), batchv1.JobComplete, "")
					return &job
				},
				wantPhase: platformv1alpha1.StepPhaseSucceeded, wantTransitions: true,
			}),
			Entry("Job failed: Failed with the Job's message", statusCase{
				job: func(name string) *batchv1.Job {
					job := withCondition(jobNamed(name), batchv1.JobFailed, "BackoffLimitExceeded")
					return &job
				},
				wantPhase: platformv1alpha1.StepPhaseFailed, wantMessage: "BackoffLimitExceeded", wantTransitions: true,
			}),
			Entry("status has the current hash and Succeeded, no Job: no objects, entry kept", statusCase{
				previous: func(hash, name string) *platformv1alpha1.StepStatus {
					return &platformv1alpha1.StepStatus{ID: "db", Hash: hash, Pipeline: &platformv1alpha1.StepOutputs{Job: name}, Phase: platformv1alpha1.StepPhaseSucceeded,
						LastTransitionTime: metav1.NewTime(now.Add(-time.Hour))}
				},
				wantPhase: platformv1alpha1.StepPhaseSucceeded,
			}),
			Entry("phase unchanged: LastTransitionTime kept", statusCase{
				job: func(name string) *batchv1.Job { return jobNamed(name) },
				previous: func(hash, name string) *platformv1alpha1.StepStatus {
					return &platformv1alpha1.StepStatus{ID: "db", Hash: hash, Pipeline: &platformv1alpha1.StepOutputs{Job: name}, Phase: platformv1alpha1.StepPhaseRunning,
						LastTransitionTime: metav1.NewTime(now.Add(-time.Hour))}
				},
				wantPhase: platformv1alpha1.StepPhaseRunning,
			}),
			Entry("phase changed: LastTransitionTime is now", statusCase{
				job: func(name string) *batchv1.Job {
					job := withCondition(jobNamed(name), batchv1.JobComplete, "")
					return &job
				},
				previous: func(hash, name string) *platformv1alpha1.StepStatus {
					return &platformv1alpha1.StepStatus{ID: "db", Hash: hash, Pipeline: &platformv1alpha1.StepOutputs{Job: name}, Phase: platformv1alpha1.StepPhaseRunning,
						LastTransitionTime: metav1.NewTime(now.Add(-time.Hour))}
				},
				wantPhase: platformv1alpha1.StepPhaseSucceeded, wantTransitions: true,
			}),
		)

		It("runs again with a new Job when an older hash Succeeded", func() {
			rr := withSteps(request("my-db", map[string]any{"size": "large"}), platformv1alpha1.StepStatus{
				ID: "db", Hash: "0000000000", Pipeline: &platformv1alpha1.StepOutputs{Job: "my-db-db-0000000000"}, Phase: platformv1alpha1.StepPhaseSucceeded,
				LastTransitionTime: metav1.NewTime(now.Add(-time.Hour)),
			})

			desiredState := generateDesiredStateAt(rr, now)

			Expect(jobOf(desiredState.Objects).Name).NotTo(Equal("my-db-db-0000000000"))
			Expect(desiredState.Steps[0].Phase).To(Equal(platformv1alpha1.StepPhaseRunning))
			Expect(desiredState.Steps[0].LastTransitionTime.Time).To(BeTemporally("==", now))
		})
	})

	Describe("the pipeline step's Work", func() {
		pipelineWork := func(name, pipelineName string) platformv1alpha1.Work {
			return platformv1alpha1.Work{ObjectMeta: metav1.ObjectMeta{
				Name:   name,
				Labels: map[string]string{platformv1alpha1.PipelineNameLabel: pipelineName},
			}}
		}

		It("is empty until the pipeline has written its Work", func() {
			desiredState, err := steps.GenerateDesiredState(resourceSteps, request("my-db", nil), steps.Observed{}, platformv1alpha1.WorkflowActionConfigure, time.Now())
			Expect(err).NotTo(HaveOccurred())

			Expect(desiredState.Steps).To(ConsistOf(HaveField("Pipeline.Work", BeEmpty())))
		})

		It("names the Work the step's pipeline wrote, next to its Job", func() {
			rr := request("my-db", nil)
			first, err := steps.GenerateDesiredState(resourceSteps, rr, steps.Observed{}, platformv1alpha1.WorkflowActionConfigure, time.Now())
			Expect(err).NotTo(HaveOccurred())
			job := jobNamed(first.Steps[0].Pipeline.Job)
			job.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}}

			desiredState, err := steps.GenerateDesiredState(resourceSteps, rr, steps.Observed{
				Jobs:  []batchv1.Job{*job},
				Works: []platformv1alpha1.Work{pipelineWork("database-my-db-other-abcde", "other"), pipelineWork("database-my-db-db-12345", "db")},
			}, platformv1alpha1.WorkflowActionConfigure, time.Now())
			Expect(err).NotTo(HaveOccurred())

			Expect(desiredState.Steps).To(ConsistOf(SatisfyAll(
				HaveField("Phase", platformv1alpha1.StepPhaseSucceeded),
				HaveField("Pipeline.Job", job.Name),
				HaveField("Pipeline.Work", "database-my-db-db-12345"),
			)))
		})

		It("is filled in when the Work is observed after the step has already succeeded", func() {
			rr := request("my-db", nil)
			first, err := steps.GenerateDesiredState(resourceSteps, rr, steps.Observed{}, platformv1alpha1.WorkflowActionConfigure, time.Now())
			Expect(err).NotTo(HaveOccurred())
			succeeded := first.Steps[0]
			succeeded.Phase = platformv1alpha1.StepPhaseSucceeded
			setStepStatus(rr, []platformv1alpha1.StepStatus{succeeded})

			desiredState, err := steps.GenerateDesiredState(resourceSteps, rr, steps.Observed{Works: []platformv1alpha1.Work{pipelineWork("database-my-db-db-12345", "db")}}, platformv1alpha1.WorkflowActionConfigure, time.Now())
			Expect(err).NotTo(HaveOccurred())

			Expect(desiredState.Objects).To(BeEmpty())
			Expect(desiredState.Steps).To(ConsistOf(HaveField("Pipeline.Work", "database-my-db-db-12345")))
		})
	})

	Describe("for the Promise's own step", func() {
		var promise *platformv1alpha1.Promise

		BeforeEach(func() {
			promise = storedPromiseWithPromiseSteps(dbStep("acme/setup:1.0"))
		})

		stepsOfThePromise := func() steps.WorkflowSteps {
			g, err := steps.BuildWorkflowSteps(promise, "", platformv1alpha1.WorkflowTypePromise)
			Expect(err).NotTo(HaveOccurred())
			return g
		}

		It("creates a Job for the Promise named after the Promise and the step", func() {
			job := jobOf(generateDesiredState(stepsOfThePromise(), promiseObject(promise)))

			Expect(job.Name).To(MatchRegexp(`^database-db-[0-9a-f]{10}$`))
			Expect(job.Namespace).To(Equal(promise.PromiseWorkflowNamespace()))
			Expect(job.Labels).To(HaveKeyWithValue(steps.StepLabel, "db"))
			Expect(job.Labels).To(HaveKeyWithValue(platformv1alpha1.PromiseNameLabel, "database"))
			Expect(job.Labels).To(HaveKeyWithValue(platformv1alpha1.WorkflowTypeLabel, string(platformv1alpha1.WorkflowTypePromise)))
			Expect(job.Labels).NotTo(HaveKey(platformv1alpha1.ResourceNameLabel))
			Expect(job.OwnerReferences).To(ContainElement(HaveField("UID", BeEquivalentTo("promise-uid"))))
			Expect(job.Spec.Template.Spec.InitContainers).To(ContainElement(HaveField("Image", "acme/setup:1.0")))
		})

		It("does not run the step again once it has finished for the Promise's spec", func() {
			obj := promiseObject(promise)
			first, err := steps.GenerateDesiredState(stepsOfThePromise(), obj, steps.Observed{}, platformv1alpha1.WorkflowActionConfigure, time.Now())
			Expect(err).NotTo(HaveOccurred())

			promise.Status.Kratix.Steps = []platformv1alpha1.StepStatus{first.Steps[0]}
			promise.Status.Kratix.Steps[0].Phase = platformv1alpha1.StepPhaseSucceeded

			Expect(generateDesiredState(stepsOfThePromise(), promiseObject(promise))).To(BeEmpty())
		})
	})

	It("does not run a step that only has a delete pipeline", func() {
		g, err := steps.BuildWorkflowSteps(storedPromise(platformv1.Step{ID: "db", Pipeline: &platformv1.PipelineStep{
			Delete: dbStep("acme/teardown:1.0").Pipeline.Configure,
		}}), "v1.2.0", platformv1alpha1.WorkflowTypeResource)
		Expect(err).NotTo(HaveOccurred())

		desiredState, err := steps.GenerateDesiredState(g, request("my-db", nil), steps.Observed{}, platformv1alpha1.WorkflowActionConfigure, time.Now())
		Expect(err).NotTo(HaveOccurred())
		Expect(desiredState.Objects).To(BeEmpty())
		Expect(desiredState.Steps).To(BeEmpty())
	})

	Describe("GenerateDesiredState to delete", func() {
		var stepsWithDeletePipeline steps.WorkflowSteps

		BeforeEach(func() {
			step := dbStep("acme/provision:1.0")
			step.Pipeline.Delete = &platformv1alpha1.PipelineSpec{
				Containers: []platformv1alpha1.Container{{Name: "teardown", Image: "acme/teardown:1.0"}},
			}
			var err error
			stepsWithDeletePipeline, err = steps.BuildWorkflowSteps(storedPromise(step), "v1.2.0", platformv1alpha1.WorkflowTypeResource)
			Expect(err).NotTo(HaveOccurred())
		})

		generateDesiredStateForDelete := func(g steps.WorkflowSteps, rr *unstructured.Unstructured, jobs ...batchv1.Job) steps.DesiredState {
			desiredState, err := steps.GenerateDesiredState(g, rr, steps.Observed{Jobs: jobs}, platformv1alpha1.WorkflowActionDelete, time.Now())
			Expect(err).NotTo(HaveOccurred())
			return desiredState
		}

		It("creates a Job that runs the step's delete pipeline", func() {
			rr := request("my-db", map[string]any{"size": "small"})
			desiredState := generateDesiredStateForDelete(stepsWithDeletePipeline, rr)

			job := jobOf(desiredState.Objects)
			Expect(job.Name).To(MatchRegexp(`^my-db-db-[0-9a-f]{10}$`))
			Expect(job.Name).NotTo(Equal(jobNameFor(stepsWithDeletePipeline, rr)))
			Expect(job.Labels).To(HaveKeyWithValue(steps.StepLabel, "db"))
			Expect(job.Labels).To(HaveKeyWithValue(platformv1alpha1.WorkflowActionLabel, string(platformv1alpha1.WorkflowActionDelete)))
			Expect(job.Spec.Template.Spec.InitContainers).To(ContainElement(HaveField("Image", "acme/teardown:1.0")))
			Expect(job.Spec.Template.Spec.InitContainers).NotTo(ContainElement(HaveField("Image", "acme/provision:1.0")))
			Expect(desiredState.Steps).To(ConsistOf(SatisfyAll(
				HaveField("ID", "db"), HaveField("Pipeline.Job", job.Name), HaveField("Phase", platformv1alpha1.StepPhaseRunning),
			)))
		})

		It("records no Work for a delete pipeline", func() {
			rr := request("my-db", map[string]any{"size": "small"})
			desiredState, err := steps.GenerateDesiredState(stepsWithDeletePipeline, rr, steps.Observed{Works: []platformv1alpha1.Work{{ObjectMeta: metav1.ObjectMeta{
				Name: "database-my-db-db-12345", Labels: map[string]string{platformv1alpha1.PipelineNameLabel: "db"},
			}}}}, platformv1alpha1.WorkflowActionDelete, time.Now())
			Expect(err).NotTo(HaveOccurred())

			Expect(desiredState.Steps).To(ConsistOf(HaveField("Pipeline.Work", BeEmpty())))
		})

		It("counts a step with no delete pipeline and no Works as gone", func() {
			desiredState := generateDesiredStateForDelete(resourceSteps, request("my-db", map[string]any{"size": "small"}))
			Expect(desiredState.Objects).To(BeEmpty())
			Expect(desiredState.Steps).To(ConsistOf(SatisfyAll(
				HaveField("ID", "db"), HaveField("Phase", platformv1alpha1.StepPhaseSucceeded), HaveField("Pipeline", BeNil()),
			)))
		})

		It("waits while the step's configure Job is still running", func() {
			rr := request("my-db", map[string]any{"size": "small"})
			configureJob := jobOf(generateDesiredState(stepsWithDeletePipeline, rr))

			desiredState := generateDesiredStateForDelete(stepsWithDeletePipeline, rr, *configureJob)

			Expect(desiredState.Objects).To(BeEmpty())
			Expect(desiredState.Steps).To(ConsistOf(HaveField("Phase", platformv1alpha1.StepPhasePending)))
		})

		It("does not run the delete pipeline again once it has succeeded, even if its Job is gone", func() {
			rr := request("my-db", map[string]any{"size": "small"})
			first := generateDesiredStateForDelete(stepsWithDeletePipeline, rr)
			succeeded := first.Steps[0]
			succeeded.Phase = platformv1alpha1.StepPhaseSucceeded
			raw, err := json.Marshal([]platformv1alpha1.StepStatus{succeeded})
			Expect(err).NotTo(HaveOccurred())
			var entries []any
			Expect(json.Unmarshal(raw, &entries)).To(Succeed())
			Expect(unstructured.SetNestedSlice(rr.Object, entries, "status", "kratix", "steps")).To(Succeed())

			desiredState := generateDesiredStateForDelete(stepsWithDeletePipeline, rr)

			Expect(desiredState.Objects).To(BeEmpty())
			Expect(desiredState.Steps).To(ConsistOf(HaveField("Phase", platformv1alpha1.StepPhaseSucceeded)))
		})
	})

	Describe("ReadStatus", func() {
		It("returns nothing when the request has no step status", func() {
			entries, err := steps.ReadStatus(request("my-db", nil))
			Expect(err).NotTo(HaveOccurred())
			Expect(entries).To(BeEmpty())
		})

		It("errors when the step status can't be read", func() {
			rr := request("my-db", nil)
			rr.Object["status"] = map[string]any{"kratix": map[string]any{"steps": "not-a-list"}}
			_, err := steps.ReadStatus(rr)
			Expect(err).To(HaveOccurred())
		})
	})

})
