package system_test

import (
	"fmt"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/syntasso/kratix/test/kubeutils"
)

var _ = Describe("Workflow-defined RBAC", Label("rbac"), func() {
	kratixSystemNs := "-n=kratix-platform-system"
	promiseWorkflowLabels := strings.Join([]string{
		"kratix.io/pipeline-name=rbac-pro",
		"kratix.io/pipeline-namespace=kratix-platform-system",
		"kratix.io/promise-name=rbac-promise",
	}, ",")
	resourceWorkflowLabels := strings.Join([]string{
		"kratix.io/pipeline-name=rbac-res",
		"kratix.io/pipeline-namespace=default",
		"kratix.io/promise-name=rbac-promise",
	}, ",")

	namespaceLabel := ",kratix.io/resource-namespace=default"
	kratixSystemNamespaceLabel := ",kratix.io/resource-namespace=kratix-platform-system"
	allNamespacesLabel := ",kratix.io/resource-namespace=kratix_all_namespaces"

	BeforeEach(func() {
		SetDefaultEventuallyTimeout(2 * time.Minute)
		SetDefaultEventuallyPollingInterval(2 * time.Second)
		kubeutils.SetTimeoutAndInterval(2*time.Minute, 2*time.Second)

		platform.Kubectl("apply", "-f", "assets/rbac/resources.yaml")
		platform.Kubectl("apply", "-f", "assets/rbac/promise.yaml")
	})

	It("enables the workflows to access resources", func() {
		By("successfully completing the promise workflows", func() {
			Eventually(func() string { return platform.Kubectl("get", "promises", "rbac-promise") }).Should(ContainSubstring("Available"))
			Eventually(func() string {
				return platform.Kubectl("get", "promises", "rbac-promise", "-o=jsonpath='{.status.conditions}'")
			}).Should(ContainSubstring("PipelinesExecutedSuccessfully"))
		})

		By("letting a ClusterRole aggregate access to the Promise's requests", func() {
			platform.Kubectl("apply", "-f", "assets/rbac/aggregated-roles.yaml")
			DeferCleanup(func() { platform.Kubectl("delete", "-f", "assets/rbac/aggregated-roles.yaml", "--ignore-not-found") })

			viewer := "--as=system:serviceaccount:default:rbac-test-viewer"
			editor := "--as=system:serviceaccount:default:rbac-test-editor"
			Eventually(func() string {
				return platform.KubectlAllowFail("auth", "can-i", "list", "rbacbundle.test.kratix.io", viewer)
			}).Should(ContainSubstring("yes"))
			Expect(platform.KubectlAllowFail("auth", "can-i", "create", "rbacbundle.test.kratix.io", viewer)).To(ContainSubstring("no"))
			Eventually(func() string {
				return platform.KubectlAllowFail("auth", "can-i", "create", "rbacbundle.test.kratix.io", editor)
			}).Should(ContainSubstring("yes"))
			Expect(platform.KubectlAllowFail("auth", "can-i", "update", "rbacbundle.test.kratix.io", "--subresource=status", editor)).To(ContainSubstring("no"))
		})

		var promiseRoleName, promiseRoleBindingName, promiseNamespacedCRName, promiseAllNamespacesCRName string
		By("creating the rbac objects", func() {
			promiseRoleName = strings.TrimSuffix(platform.Kubectl("get", "role", "-l", promiseWorkflowLabels, "-o=name", kratixSystemNs), "\n")
			promiseRoleBindingName = strings.TrimSuffix(platform.Kubectl("get", "rolebinding", "-l", promiseWorkflowLabels, "-o=name", kratixSystemNs), "\n")
			promiseNamespacedCRName = strings.TrimSuffix(platform.Kubectl("get", "clusterrole", "-l", promiseWorkflowLabels+namespaceLabel, "-o=name"), "\n")
			promiseAllNamespacesCRName = strings.TrimSuffix(platform.Kubectl("get", "clusterrole", "-l", promiseWorkflowLabels+allNamespacesLabel, "-o=name"), "\n")

			Expect(promiseRoleName).To(ContainSubstring("rbac-promise-promise-configure-rbac-pro"), "role not found")
			Expect(promiseRoleBindingName).To(ContainSubstring("rbac-promise-promise-configure-rbac-pro"), "role binding not found")
			Expect(promiseNamespacedCRName).To(ContainSubstring("rbac-promise-promise-configure-rbac-pro-default"), "namespaced clusterrole not found")
			Expect(promiseAllNamespacesCRName).To(ContainSubstring("rbac-promise-promise-configure-rbac-pro-kratix-all-names"), "all-namespaces clusterrole not found")
		})

		By("not recreating those objects on promise updates", func() {
			creationTimestampJsonPath := `-o=jsonpath='{.metadata.creationTimestamp}'`
			roleCreationTimestamp := platform.Kubectl("get", promiseRoleName, creationTimestampJsonPath, kratixSystemNs)
			roleBindingCreationTimestamp := platform.Kubectl("get", promiseRoleBindingName, creationTimestampJsonPath, kratixSystemNs)
			namespacedCRCreationTimestamp := platform.Kubectl("get", promiseNamespacedCRName, creationTimestampJsonPath)
			allNamespacesCRCreationTimestamp := platform.Kubectl("get", promiseAllNamespacesCRName, creationTimestampJsonPath)

			By("forcing a promise update", func() {
				platform.Kubectl("label", "promise", "rbac-promise", "kratix.io/manual-reconciliation=true")
				jsonpath := `-o=jsonpath='{.status.conditions[?(@.type=="ConfigureWorkflowCompleted")].lastTransitionTime}'`
				lastPipelineExecution := platform.Kubectl("get", "promise", "rbac-promise", jsonpath)
				Eventually(func() string {
					return platform.Kubectl("get", "promises", "rbac-promise", "-o=jsonpath='{.status.lastAvailableTime}'")
				}).ShouldNot(Equal(lastPipelineExecution))
			})

			By("checking the rbac objects were not recreated", func() {
				Expect(platform.Kubectl("get", promiseRoleName, creationTimestampJsonPath, kratixSystemNs)).To(Equal(roleCreationTimestamp))
				Expect(platform.Kubectl("get", promiseRoleBindingName, creationTimestampJsonPath, kratixSystemNs)).To(Equal(roleBindingCreationTimestamp))
				Expect(platform.Kubectl("get", promiseNamespacedCRName, creationTimestampJsonPath)).To(Equal(namespacedCRCreationTimestamp))
				Expect(platform.Kubectl("get", promiseAllNamespacesCRName, creationTimestampJsonPath)).To(Equal(allNamespacesCRCreationTimestamp))
			})
		})

		var resRoleName, resRoleBindingName, resNamespacedCRName, resAllNamespacesCRName string
		By("successfully completing the resource workflows", func() {
			platform.Kubectl("apply", "-f", "assets/rbac/resource-request.yaml")

			Eventually(func() string {
				return platform.Kubectl("get", "rbacbundle", "rbac-resource-request")
			}).Should(ContainSubstring("Resource requested"))

			Eventually(func() string {
				return platform.Kubectl("get", "rbacbundle", "rbac-resource-request", "-o=jsonpath='{.status.conditions}'")
			}).Should(ContainSubstring("PipelinesExecutedSuccessfully"))
		})

		By("creating the rbac objects for the resource workflow", func() {
			resRoleName = platform.Kubectl("get", "role", "-l", resourceWorkflowLabels, "-o=name")
			resRoleBindingName = platform.Kubectl("get", "rolebinding", "-l", resourceWorkflowLabels, "-o=name")
			resNamespacedCRName = platform.Kubectl("get", "clusterrole", "-l", resourceWorkflowLabels+kratixSystemNamespaceLabel, "-o=name")
			resAllNamespacesCRName = platform.Kubectl("get", "clusterrole", "-l", resourceWorkflowLabels+allNamespacesLabel, "-o=name")

			Expect(resRoleName).To(ContainSubstring("rbac-promise-resource-configure-rbac-res"), "role not found")
			Expect(resRoleBindingName).To(ContainSubstring("rbac-promise-resource-configure-rbac-res"), "role binding not found")
			Expect(resNamespacedCRName).To(ContainSubstring("rbac-promise-resource-configure-rbac-res-kratix-plat"), "namespaced clusterrole not found")
			Expect(resAllNamespacesCRName).To(ContainSubstring("rbac-promise-resource-configure-rbac-res-kratix-all"), "all-namespaces clusterrole not found")
		})

		By("not adding a version hash to the RBAC names of an unversioned promise", func() {
			sa := strings.TrimSpace(platform.Kubectl("get", "sa", "-l", "kratix.io/promise-name=rbac-promise", "-o=name"))
			Expect(sa).To(Equal("serviceaccount/rbac-promise-resource-configure-rbac-res"))
			Expect(strings.TrimSpace(platform.Kubectl("get", sa, `-o=jsonpath={.metadata.labels.kratix\.io/promise-version}`))).To(Equal("not-set"))
		})

		By("creating roles with provided permissions", func() {
			resourceSaName := strings.Split(platform.Kubectl("get", "sa", "-l", "kratix.io/promise-name=rbac-promise", "-o=name"), "/")[1]
			resourceSaArgs := strings.TrimSpace(fmt.Sprintf("--as=system:serviceaccount:default:%s", resourceSaName))
			Expect(platform.KubectlAllowFail("auth", "can-i", "get", "secrets", resourceSaArgs)).To(ContainSubstring("no"))
			Expect(platform.KubectlAllowFail("auth", "can-i", "get", kratixSystemNs, "configmaps", resourceSaArgs)).To(ContainSubstring("no"))
			Expect(platform.Kubectl("auth", "can-i", "get", "secrets/rbac-resource-secret", resourceSaArgs)).To(ContainSubstring("yes"))
			Expect(platform.Kubectl("auth", "can-i", "get", kratixSystemNs, "configmaps/rbac-promise-cm", resourceSaArgs)).To(ContainSubstring("yes"))
			Expect(platform.Kubectl("auth", "can-i", "get", "promises", resourceSaArgs)).To(ContainSubstring("yes"))

			promiseSaName := strings.Split(platform.Kubectl("get", kratixSystemNs, "sa", "-l", "kratix.io/promise-name=rbac-promise", "-o=name"), "/")[1]
			promiseSaArgs := strings.TrimSpace(fmt.Sprintf("--as=system:serviceaccount:kratix-platform-system:%s", promiseSaName))
			Expect(platform.KubectlAllowFail("auth", "can-i", "get", "configmaps", promiseSaArgs)).To(ContainSubstring("no"))
			Expect(platform.KubectlAllowFail("auth", "can-i", "get", kratixSystemNs, "configmaps", promiseSaArgs)).To(ContainSubstring("no"))
			Expect(platform.Kubectl("auth", "can-i", "get", "secrets", promiseSaArgs)).To(ContainSubstring("yes"))
			Expect(platform.Kubectl("auth", "can-i", "get", kratixSystemNs, "configmaps/rbac-promise-cm", promiseSaArgs)).To(ContainSubstring("yes"))
			Expect(platform.Kubectl("auth", "can-i", "-n=default", "get", "configmaps/rbac-promise-default-cm", promiseSaArgs)).To(ContainSubstring("yes"))
		})

		By("keeping the rbac objects for the resource workflow when the resource is deleted", func() {
			platform.EventuallyKubectlDelete("rbacbundle", "rbac-resource-request")

			resRoleName = platform.Kubectl("get", "role", "-l", resourceWorkflowLabels, "-o=name")
			resRoleBindingName = platform.Kubectl("get", "rolebinding", "-l", resourceWorkflowLabels, "-o=name")
			resNamespacedCRName = platform.Kubectl("get", "clusterrole", "-l", resourceWorkflowLabels+kratixSystemNamespaceLabel, "-o=name")
			resAllNamespacesCRName = platform.Kubectl("get", "clusterrole", "-l", resourceWorkflowLabels+allNamespacesLabel, "-o=name")

			Expect(resRoleName).To(ContainSubstring("rbac-promise-resource-configure-rbac-res"), "role was deleted")
			Expect(resRoleBindingName).To(ContainSubstring("rbac-promise-resource-configure-rbac-res"), "role binding was deleted")
			Expect(resNamespacedCRName).To(ContainSubstring("rbac-promise-resource-configure-rbac-res-kratix-plat"), "namespaced clusterrole was deleted")
			Expect(resAllNamespacesCRName).To(ContainSubstring("rbac-promise-resource-configure-rbac-res-kratix-all"), "all-namespaces clusterrole was deleted")
		})

		By("deleting all the rbac objects for the promise workflow when the promise is deleted", func() {
			platform.EventuallyKubectlDelete("promise", "rbac-promise")

			Eventually(func(g Gomega) {
				g.Expect(platform.Kubectl("get", "role", "-l", promiseWorkflowLabels, "-o=name", kratixSystemNs)).To(BeEmpty())
				g.Expect(platform.Kubectl("get", "rolebinding", "-l", promiseWorkflowLabels, "-o=name", kratixSystemNs)).To(BeEmpty())
				g.Expect(platform.Kubectl("get", "clusterrole", "-l", promiseWorkflowLabels+kratixSystemNamespaceLabel, "-o=name")).To(BeEmpty())
				g.Expect(platform.Kubectl("get", "clusterrole", "-l", promiseWorkflowLabels+allNamespacesLabel, "-o=name")).To(BeEmpty())

				g.Expect(platform.Kubectl("get", "role", "-l", resourceWorkflowLabels, "-o=name")).To(BeEmpty())
				g.Expect(platform.Kubectl("get", "rolebinding", "-l", resourceWorkflowLabels, "-o=name")).To(BeEmpty())
				g.Expect(platform.Kubectl("get", "clusterrole", "-l", resourceWorkflowLabels+kratixSystemNamespaceLabel, "-o=name")).To(BeEmpty())
				g.Expect(platform.Kubectl("get", "clusterrole", "-l", resourceWorkflowLabels+allNamespacesLabel, "-o=name")).To(BeEmpty())

				g.Expect(platform.Kubectl("get", "clusterrole", "rbac-promise-promise-view", "rbac-promise-promise-edit", "--ignore-not-found", "-o=name")).To(BeEmpty())
			}).Should(Succeed(), "RBAC objects were not cleaned up after promise deletion")
		})
	})
})
