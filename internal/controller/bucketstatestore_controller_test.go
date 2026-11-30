/*
Copyright 2021 Syntasso.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package controller_test

import (
	"context"
	"errors"
	"time"

	"github.com/go-logr/logr"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	v1alpha1 "github.com/syntasso/kratix/api/v1alpha1"
	"github.com/syntasso/kratix/internal/controller"
	"github.com/syntasso/kratix/lib/writers"
	"github.com/syntasso/kratix/lib/writers/writersfakes"
)

var _ = Describe("BucketStateStore Controller", func() {
	var (
		bucketStateStore         *v1alpha1.BucketStateStore
		updatedBucketStateStore  *v1alpha1.BucketStateStore
		reconciler               *controller.BucketStateStoreReconciler
		fakeWriter               *writersfakes.FakeStateStoreWriter
		eventRecorder            *events.FakeRecorder
		secret                   *corev1.Secret
		ctx                      context.Context
		testBucketStateStoreName types.NamespacedName
		secretName               string
		repositoryCache          controller.RepositoryCache
	)

	BeforeEach(func() {
		ctx = context.Background()

		testBucketStateStoreName = types.NamespacedName{
			Name: "default-store",
		}

		secretName = "store-secret"
		repositoryCache = controller.NewRepositoryCache()
		eventRecorder = events.NewFakeRecorder(1024)

		fakeWriter = &writersfakes.FakeStateStoreWriter{}
		controller.SetNewS3Writer(
			func(l logr.Logger, s v1alpha1.BucketStateStoreSpec, d string, c map[string][]byte) (writers.StateStoreWriter, error) {
				return fakeWriter, nil
			},
		)
		fakeWriter.UpdateFilesReturns("", nil)
		fakeWriter.ValidatePermissionsReturns(nil)

		reconciler = &controller.BucketStateStoreReconciler{
			Client:          fakeK8sClient,
			Scheme:          scheme.Scheme,
			Log:             ctrl.Log.WithName("controllers").WithName("BucketStateStore"),
			EventRecorder:   eventRecorder,
			RepositoryCache: repositoryCache,
		}

		bucketStateStore = &v1alpha1.BucketStateStore{
			ObjectMeta: metav1.ObjectMeta{
				Name: "default-store",
			},
			TypeMeta: metav1.TypeMeta{
				Kind:       "BucketStateStore",
				APIVersion: "platform.kratix.io/v1alpha1",
			},
			Spec: v1alpha1.BucketStateStoreSpec{
				BucketName: "default-store",
				Endpoint:   "localhost:3000",
				StateStoreCoreFields: v1alpha1.StateStoreCoreFields{
					SecretRef: &corev1.SecretReference{
						Name:      secretName,
						Namespace: "default",
					},
				},
			},
		}

		secret = &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      secretName,
				Namespace: "default",
			},
			TypeMeta: metav1.TypeMeta{
				Kind:       "Secret",
				APIVersion: "v1",
			},
			Data: map[string][]byte{
				"accessKeyID":     []byte("my-access-key"),
				"secretAccessKey": []byte("my-secret-access-key"),
			},
		}

		updatedBucketStateStore = &v1alpha1.BucketStateStore{}
	})

	When("the BucketStateStore is deleted", func() {
		var endpoints []string

		BeforeEach(func() {
			endpoints = nil
			controller.SetNewS3Writer(
				func(l logr.Logger, s v1alpha1.BucketStateStoreSpec, d string, c map[string][]byte) (writers.StateStoreWriter, error) {
					endpoints = append(endpoints, s.Endpoint)
					return fakeWriter, nil
				},
			)

			Expect(fakeK8sClient.Create(ctx, bucketStateStore)).To(Succeed())
			Expect(fakeK8sClient.Create(ctx, secret)).To(Succeed())
			_, err := t.reconcileUntilCompletion(reconciler, bucketStateStore)
			Expect(err).NotTo(HaveOccurred())
			_, err = repositoryCache.GetRepositoryByTypeAndName("BucketStateStore", bucketStateStore.GetName())
			Expect(err).NotTo(HaveOccurred())

			Expect(fakeK8sClient.Delete(ctx, bucketStateStore)).To(Succeed())
			_, err = t.reconcileUntilCompletion(reconciler, bucketStateStore)
			Expect(err).NotTo(HaveOccurred())
		})

		It("removes the store from the cache", func() {
			_, err := repositoryCache.GetRepositoryByTypeAndName("BucketStateStore", bucketStateStore.GetName())
			Expect(err).To(MatchError(controller.ErrCacheMiss))
		})

		When("a BucketStateStore with the same name is created again", func() {
			BeforeEach(func() {
				recreated := &v1alpha1.BucketStateStore{
					ObjectMeta: metav1.ObjectMeta{Name: bucketStateStore.GetName()},
					Spec:       *bucketStateStore.Spec.DeepCopy(),
				}
				recreated.Spec.Endpoint = "localhost:4000"
				Expect(fakeK8sClient.Create(ctx, recreated)).To(Succeed())

				_, err := t.reconcileUntilCompletion(reconciler, recreated)
				Expect(err).NotTo(HaveOccurred())
			})

			It("uses the new settings", func() {
				Expect(endpoints).To(Equal([]string{"localhost:3000", "localhost:4000"}))
				_, err := repositoryCache.GetRepositoryByTypeAndName("BucketStateStore", bucketStateStore.GetName())
				Expect(err).NotTo(HaveOccurred())
			})
		})
	})

	Describe("deletion policy", func() {
		var writersCreated int

		createAndReconcile := func() {
			Expect(fakeK8sClient.Create(ctx, bucketStateStore)).To(Succeed())
			_, err := t.reconcileUntilCompletion(reconciler, bucketStateStore)
			Expect(err).NotTo(HaveOccurred())
		}

		changePolicyToOrphan := func() {
			Expect(fakeK8sClient.Get(ctx, testBucketStateStoreName, updatedBucketStateStore)).To(Succeed())
			updatedBucketStateStore.Spec.DeletionPolicy = v1alpha1.StateStoreDeletionPolicyOrphan
			updatedBucketStateStore.Generation++
			Expect(fakeK8sClient.Update(ctx, updatedBucketStateStore)).To(Succeed())
			_, err := t.reconcileUntilCompletion(reconciler, bucketStateStore)
			Expect(err).NotTo(HaveOccurred())
		}

		BeforeEach(func() {
			writersCreated = 0
			controller.SetNewS3Writer(
				func(l logr.Logger, s v1alpha1.BucketStateStoreSpec, d string, c map[string][]byte) (writers.StateStoreWriter, error) {
					writersCreated++
					return fakeWriter, nil
				},
			)

			bucketStateStore.Generation = 1
		})

		When("the policy is waitForDestinations", func() {
			BeforeEach(func() {
				bucketStateStore.Spec.DeletionPolicy = v1alpha1.StateStoreDeletionPolicyWaitForDestinations
			})

			When("its secret does not exist", func() {
				BeforeEach(createAndReconcile)

				It("adds the finalizer", func() {
					Expect(fakeK8sClient.Get(ctx, testBucketStateStoreName, updatedBucketStateStore)).To(Succeed())
					Expect(updatedBucketStateStore.GetFinalizers()).To(ConsistOf("kratix.io/wait-for-destinations"))
				})
			})

			When("its secret exists", func() {
				BeforeEach(func() {
					Expect(fakeK8sClient.Create(ctx, secret)).To(Succeed())
					createAndReconcile()
				})

				It("adds the finalizer", func() {
					Expect(fakeK8sClient.Get(ctx, testBucketStateStoreName, updatedBucketStateStore)).To(Succeed())
					Expect(updatedBucketStateStore.GetFinalizers()).To(ConsistOf("kratix.io/wait-for-destinations"))
				})

				When("the policy is changed to orphan", func() {
					BeforeEach(changePolicyToOrphan)

					It("removes the finalizer", func() {
						Expect(fakeK8sClient.Get(ctx, testBucketStateStoreName, updatedBucketStateStore)).To(Succeed())
						Expect(updatedBucketStateStore.GetFinalizers()).To(BeEmpty())
					})
				})

				When("it is deleted", func() {
					When("a Destination with cleanup all uses it", func() {
						BeforeEach(func() {
							Expect(fakeK8sClient.Create(ctx, newStateStoreDestination("dest-a", "BucketStateStore", bucketStateStore.Name, v1alpha1.DestinationCleanupAll))).To(Succeed())
							Expect(fakeK8sClient.Create(ctx, newStateStoreDestination("dest-keep", "BucketStateStore", bucketStateStore.Name, v1alpha1.DestinationCleanupNone))).To(Succeed())
							Expect(fakeK8sClient.Create(ctx, newStateStoreDestination("dest-other", "GitStateStore", bucketStateStore.Name, v1alpha1.DestinationCleanupAll))).To(Succeed())

							Expect(fakeK8sClient.Delete(ctx, bucketStateStore)).To(Succeed())
							bumpGeneration(bucketStateStore)
							_, err := t.reconcileUntilCompletion(reconciler, bucketStateStore)
							Expect(err).NotTo(HaveOccurred())
						})

						It("keeps the store and its finalizer", func() {
							Expect(fakeK8sClient.Get(ctx, testBucketStateStoreName, updatedBucketStateStore)).To(Succeed())
							Expect(updatedBucketStateStore.GetFinalizers()).To(ConsistOf("kratix.io/wait-for-destinations"))
						})

						It("lists that Destination in its status", func() {
							Expect(fakeK8sClient.Get(ctx, testBucketStateStoreName, updatedBucketStateStore)).To(Succeed())
							Expect(updatedBucketStateStore.Status.Conditions).To(ContainElement(SatisfyAll(
								HaveField("Type", "DestinationsDeleted"),
								HaveField("Status", metav1.ConditionFalse),
								HaveField("Reason", "WaitingForDestinations"),
								HaveField("Message", "Waiting for Destinations to be deleted: dest-a"),
							)))
						})

						It("keeps the repository without setting it up again", func() {
							_, err := repositoryCache.GetRepositoryByTypeAndName("BucketStateStore", bucketStateStore.GetName())
							Expect(err).NotTo(HaveOccurred())
							Expect(writersCreated).To(Equal(1))
						})

						When("the controller restarts", func() {
							BeforeEach(func() {
								repositoryCache = controller.NewRepositoryCache()
								reconciler.RepositoryCache = repositoryCache
								_, err := t.reconcileUntilCompletion(reconciler, bucketStateStore)
								Expect(err).NotTo(HaveOccurred())
							})

							It("sets up the repository again", func() {
								_, err := repositoryCache.GetRepositoryByTypeAndName("BucketStateStore", bucketStateStore.GetName())
								Expect(err).NotTo(HaveOccurred())
							})
						})

						When("the policy is changed to orphan", func() {
							BeforeEach(changePolicyToOrphan)

							It("removes the store", func() {
								Expect(fakeK8sClient.Get(ctx, testBucketStateStoreName, updatedBucketStateStore)).To(MatchError(ContainSubstring("not found")))
							})

							It("removes the repository from the cache", func() {
								_, err := repositoryCache.GetRepositoryByTypeAndName("BucketStateStore", bucketStateStore.GetName())
								Expect(err).To(MatchError(controller.ErrCacheMiss))
							})
						})

						When("that Destination is deleted", func() {
							BeforeEach(func() {
								Expect(fakeK8sClient.Delete(ctx, &v1alpha1.Destination{ObjectMeta: metav1.ObjectMeta{Name: "dest-a"}})).To(Succeed())
								_, err := t.reconcileUntilCompletion(reconciler, bucketStateStore)
								Expect(err).NotTo(HaveOccurred())
							})

							It("removes the store", func() {
								Expect(fakeK8sClient.Get(ctx, testBucketStateStoreName, updatedBucketStateStore)).To(MatchError(ContainSubstring("not found")))
							})

							It("removes the repository from the cache", func() {
								_, err := repositoryCache.GetRepositoryByTypeAndName("BucketStateStore", bucketStateStore.GetName())
								Expect(err).To(MatchError(controller.ErrCacheMiss))
							})
						})
					})

					When("only Destinations with cleanup none use it", func() {
						BeforeEach(func() {
							Expect(fakeK8sClient.Create(ctx, newStateStoreDestination("dest-keep", "BucketStateStore", bucketStateStore.Name, v1alpha1.DestinationCleanupNone))).To(Succeed())

							Expect(fakeK8sClient.Delete(ctx, bucketStateStore)).To(Succeed())
							_, err := t.reconcileUntilCompletion(reconciler, bucketStateStore)
							Expect(err).NotTo(HaveOccurred())
						})

						It("removes the store", func() {
							Expect(fakeK8sClient.Get(ctx, testBucketStateStoreName, updatedBucketStateStore)).To(MatchError(ContainSubstring("not found")))
						})

						It("removes the repository from the cache", func() {
							_, err := repositoryCache.GetRepositoryByTypeAndName("BucketStateStore", bucketStateStore.GetName())
							Expect(err).To(MatchError(controller.ErrCacheMiss))
						})
					})
				})
			})
		})

		When("the policy is orphan", func() {
			When("its secret exists", func() {
				BeforeEach(func() {
					Expect(fakeK8sClient.Create(ctx, secret)).To(Succeed())
					createAndReconcile()
				})

				It("does not add the finalizer", func() {
					Expect(fakeK8sClient.Get(ctx, testBucketStateStoreName, updatedBucketStateStore)).To(Succeed())
					Expect(updatedBucketStateStore.GetFinalizers()).To(BeEmpty())
				})
			})

			When("it has the finalizer and its secret does not exist", func() {
				BeforeEach(func() {
					bucketStateStore.SetFinalizers([]string{"kratix.io/wait-for-destinations"})
					createAndReconcile()
				})

				It("removes the finalizer", func() {
					Expect(fakeK8sClient.Get(ctx, testBucketStateStoreName, updatedBucketStateStore)).To(Succeed())
					Expect(updatedBucketStateStore.GetFinalizers()).To(BeEmpty())
				})
			})
		})
	})

	When("the BucketStateStore does not exist", func() {
		It("reconciles without error and does not requeue", func() {
			result, err := t.reconcileUntilCompletion(reconciler, bucketStateStore)
			Expect(err).NotTo(HaveOccurred())
			Expect(result).To(Equal(ctrl.Result{}))
		})
	})

	When("the BucketStateStore exists", func() {
		var result ctrl.Result
		var err error

		BeforeEach(func() {
			Expect(fakeK8sClient.Create(ctx, bucketStateStore)).To(Succeed())
			Expect(fakeK8sClient.Create(ctx, secret)).To(Succeed())
		})

		It("reconciles without error and does not requeue", func() {
			result, err := t.reconcileUntilCompletion(reconciler, bucketStateStore)
			Expect(err).NotTo(HaveOccurred())
			Expect(result).To(Equal(ctrl.Result{}))

			By("validating permissions on the state store", func() {
				Expect(fakeWriter.ValidatePermissionsCallCount()).To(Equal(2))
			})

			By("updating the status to say the state store is ready", func() {
				Expect(fakeK8sClient.Get(ctx, testBucketStateStoreName, updatedBucketStateStore)).To(Succeed())
				Expect(updatedBucketStateStore.Status.Status).To(Equal(controller.StatusReady))
				Expect(updatedBucketStateStore.Status.Conditions).To(ContainElement(SatisfyAll(
					HaveField("Type", "Ready"),
					HaveField("Message", "State store is ready"),
					HaveField("Reason", "StateStoreReady"),
					HaveField("Status", metav1.ConditionTrue),
				)))
			})

			By("firing an event to indicate the state store is ready", func() {
				Eventually(eventRecorder.Events).Should(Receive(ContainSubstring(
					"Normal Ready BucketStateStore \"default-store\" is ready")))
			})
		})

		When("the writer fails to initialise", func() {
			BeforeEach(func() {
				bucketStateStore.Status.Status = controller.StatusReady
				Expect(fakeK8sClient.Status().Update(ctx, bucketStateStore)).To(Succeed())

				controller.SetNewS3Writer(
					func(l logr.Logger, s v1alpha1.BucketStateStoreSpec, d string, c map[string][]byte) (writers.StateStoreWriter, error) {
						return fakeWriter, errors.New("writer-create-error")
					},
				)

				result, err = t.reconcileUntilCompletion(reconciler, bucketStateStore, &opts{requeueExpected: true})
			})

			It("updates the status ", func() {
				Expect(result).To(Equal(ctrl.Result{RequeueAfter: time.Second * 15}))
				Expect(err).ToNot(HaveOccurred())

				Expect(fakeK8sClient.Get(ctx, testBucketStateStoreName, updatedBucketStateStore)).To(Succeed())
				Expect(updatedBucketStateStore.Status.Status).To(Equal(controller.StatusNotReady))
				Expect(updatedBucketStateStore.Status.Conditions).To(ContainElement(SatisfyAll(
					HaveField("Type", "Ready"),
					HaveField("Message", "unable to create bucket writer: writer-create-error"),
					HaveField("Reason", "ErrorInitialisingWriter"),
					HaveField("Status", metav1.ConditionFalse),
				)))
			})

			It("fires an event to indicate writer initialization failed", func() {
				Eventually(eventRecorder.Events).Should(Receive(ContainSubstring(
					"Warning NotReady unable to create bucket writer: writer-create-error")))
			})
		})

		When("the writer fails to validate permissions", func() {
			BeforeEach(func() {
				fakeWriter.ValidatePermissionsReturns(errors.New("ARGH!"))

				bucketStateStore.Status.Status = controller.StatusReady
				Expect(fakeK8sClient.Status().Update(ctx, bucketStateStore)).To(Succeed())

				result, err = t.reconcileUntilCompletion(reconciler, bucketStateStore)
			})

			It("updates the status to say permissions validation failed", func() {
				Expect(err).To(MatchError(ContainSubstring("reconcile loop detected")))
				Expect(result).To(Equal(ctrl.Result{RequeueAfter: time.Second * 15}))

				Expect(fakeK8sClient.Get(ctx, testBucketStateStoreName, updatedBucketStateStore)).To(Succeed())
				Expect(updatedBucketStateStore.Status.Status).To(Equal(controller.StatusNotReady))
				Expect(updatedBucketStateStore.Status.Conditions).To(ContainElement(SatisfyAll(
					HaveField("Type", "Ready"),
					HaveField("Message", "Error validating state store permissions: ARGH!"),
					HaveField("Reason", "ErrorValidatingPermissions"),
					HaveField("Status", metav1.ConditionFalse),
				)))
			})

			It("fires an event to indicate permissions validation failed", func() {
				Eventually(eventRecorder.Events).Should(Receive(ContainSubstring(
					"Warning NotReady Error validating state store permissions: ARGH!")))
			})
		})
	})
})
