/*
Copyright 2026 The Kubernetes Authors.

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

package e2e

import (
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2" //nolint:revive // Ginkgo and Gomega require dot-imports.
	. "github.com/onsi/gomega"    //nolint:revive

	"sigs.k8s.io/agent-sandbox/olm/test/utils"
)

const (
	namespace           = "agent-sandbox-system"
	deploymentName      = "agent-sandbox-controller"
	metricsService      = "agent-sandbox-controller"
	routerDeployment    = "sandbox-router"
	routerServiceName   = "sandbox-router-svc"
	routerBackendName   = "olm-router-service-e2e"
	operatorPackageName = "agent-sandbox-operator"
	podLabelSelector    = "app=agent-sandbox-controller"
)

func operatorSDKCommand() string {
	if value := os.Getenv("OPERATOR_SDK"); value != "" {
		return value
	}
	return "operator-sdk"
}

var _ = Describe("Operator manifests", Ordered, func() {
	var controllerPodName string

	BeforeAll(func() {
		bundleImage := os.Getenv("OLM_BUNDLE_IMAGE")
		if bundleImage != "" {
			By("installing the operator bundle through OLM")
			cmd := exec.Command(operatorSDKCommand(), "run", "bundle", bundleImage,
				"--namespace", namespace, "--install-mode", "AllNamespaces", "--timeout", "5m")
			_, err := utils.Run(cmd)
			Expect(err).NotTo(HaveOccurred(), "Failed to install the operator bundle")
			return
		}

		By("installing CRDs")
		cmd := exec.Command("make", "install")
		_, err := utils.Run(cmd)
		Expect(err).NotTo(HaveOccurred(), "Failed to install CRDs")

		By("deploying the controller")
		cmd = exec.Command("make", "deploy", fmt.Sprintf("IMG=%s", controllerImage))
		_, err = utils.Run(cmd)
		Expect(err).NotTo(HaveOccurred(), "Failed to deploy the controller")
	})

	AfterAll(func() {
		By("cleaning up the curl pods and router backend")
		for _, podName := range []string{"curl-metrics", "curl-router"} {
			cmd := exec.Command("kubectl", "delete", "pod", podName, "-n", namespace, "--ignore-not-found")
			_, _ = utils.Run(cmd)
		}
		cmd := exec.Command("kubectl", "delete", "sandbox", routerBackendName, "-n", namespace, "--ignore-not-found")
		_, _ = utils.Run(cmd)

		if os.Getenv("OLM_BUNDLE_IMAGE") != "" {
			By("cleaning up the OLM operator")
			cmd = exec.Command(operatorSDKCommand(), "cleanup", operatorPackageName,
				"--namespace", namespace, "--delete-all", "--timeout", "5m")
			_, _ = utils.Run(cmd)
			return
		}

		By("undeploying the controller")
		cmd = exec.Command("make", "undeploy")
		_, _ = utils.Run(cmd)

		By("uninstalling CRDs")
		cmd = exec.Command("make", "uninstall")
		_, _ = utils.Run(cmd)
	})

	AfterEach(func() {
		if !CurrentSpecReport().Failed() || controllerPodName == "" {
			return
		}
		By("fetching controller pod logs after failure")
		cmd := exec.Command("kubectl", "logs", controllerPodName, "-n", namespace)
		if output, err := utils.Run(cmd); err == nil {
			_, _ = fmt.Fprintf(GinkgoWriter, "Controller logs:\n%s\n", output)
		}
	})

	SetDefaultEventuallyTimeout(2 * time.Minute)
	SetDefaultEventuallyPollingInterval(time.Second)

	It("should install all operator CRDs", func() {
		crds := []string{
			"sandboxes.agents.x-k8s.io",
			"sandboxclaims.extensions.agents.x-k8s.io",
			"sandboxwarmpools.extensions.agents.x-k8s.io",
			"sandboxtemplates.extensions.agents.x-k8s.io",
		}
		for _, crd := range crds {
			cmd := exec.Command("kubectl", "get", "crd", crd)
			_, err := utils.Run(cmd)
			Expect(err).NotTo(HaveOccurred(), "CRD %s should be installed", crd)
		}
	})

	It("should run the controller Deployment", func() {
		verifyControllerUp := func(g Gomega) {
			cmd := exec.Command("kubectl", "get",
				"pods", "-l", podLabelSelector,
				"-o", "go-template={{ range .items }}"+
					"{{ if not .metadata.deletionTimestamp }}"+
					"{{ .metadata.name }}"+
					"{{ \"\\n\" }}{{ end }}{{ end }}",
				"-n", namespace,
			)
			podOutput, err := utils.Run(cmd)
			g.Expect(err).NotTo(HaveOccurred())
			podNames := utils.GetNonEmptyLines(podOutput)
			g.Expect(podNames).To(HaveLen(1))
			controllerPodName = podNames[0]

			cmd = exec.Command("kubectl", "get", "deployment", deploymentName,
				"-o", "jsonpath={.status.readyReplicas}", "-n", namespace)
			output, err := utils.Run(cmd)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(output).To(Equal("1"))
		}
		Eventually(verifyControllerUp).Should(Succeed())
	})

	It("should serve HTTP metrics on port 8080", func() {
		By("waiting for the metrics Service endpoints")
		verifyEndpoints := func(g Gomega) {
			cmd := exec.Command("kubectl", "get", "endpoints", metricsService, "-n", namespace)
			output, err := utils.Run(cmd)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(output).To(ContainSubstring("8080"))
		}
		Eventually(verifyEndpoints).Should(Succeed())

		By("curling the metrics endpoint from a short-lived pod")
		metricsURL := fmt.Sprintf("http://%s.%s.svc.cluster.local:8080/metrics", metricsService, namespace)
		_, _ = utils.Run(exec.Command("kubectl", "delete", "pod", "curl-metrics", "-n", namespace, "--ignore-not-found"))
		cmd := exec.Command("kubectl", "run", "curl-metrics", "--restart=Never",
			"--namespace", namespace,
			"--image=curlimages/curl:8.8.0",
			"--command", "--", "/bin/sh", "-c",
			fmt.Sprintf("curl -sf %s | grep -q controller_runtime", metricsURL),
		)
		_, err := utils.Run(cmd)
		Expect(err).NotTo(HaveOccurred())

		verifyCurlSucceeded := func(g Gomega) {
			cmd := exec.Command("kubectl", "get", "pods", "curl-metrics",
				"-o", "jsonpath={.status.phase}", "-n", namespace)
			output, err := utils.Run(cmd)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(output).To(Equal("Succeeded"))
		}
		Eventually(verifyCurlSucceeded, 5*time.Minute).Should(Succeed())
	})
	It("should manage the router through OLM", func() {
		if os.Getenv("OLM_BUNDLE_IMAGE") == "" {
			Skip("set OLM_BUNDLE_IMAGE to run the OLM bundle E2E")
		}

		cmd := exec.Command("kubectl", "get", "deployment", routerDeployment,
			"-o", "jsonpath={.metadata.ownerReferences[?(@.kind==\"ClusterServiceVersion\")].name}",
			"-n", namespace)
		output, err := utils.Run(cmd)
		Expect(err).NotTo(HaveOccurred())
		csvName := strings.TrimSpace(output)
		Expect(csvName).NotTo(BeEmpty(), "router Deployment is not owned by a ClusterServiceVersion")

		cmd = exec.Command("kubectl", "get", "csv", csvName,
			"-o", "jsonpath={.status.phase}", "-n", namespace)
		output, err = utils.Run(cmd)
		Expect(err).NotTo(HaveOccurred())
		Expect(strings.TrimSpace(output)).To(Equal("Succeeded"))

		cmd = exec.Command("kubectl", "get", "service", routerServiceName, "-n", namespace)
		_, err = utils.Run(cmd)
		Expect(err).NotTo(HaveOccurred())
	})
	It("should route requests through the OLM-installed sandbox-router Service", func() {
		if os.Getenv("OLM_BUNDLE_IMAGE") == "" {
			Skip("set OLM_BUNDLE_IMAGE to run the OLM bundle E2E")
		}
		By("disabling the router Pod-IP cache so the request must use the Sandbox Service")
		cmd := exec.Command("kubectl", "patch", "deployment", routerDeployment,
			"--type=json",
			"-p", `[{"op":"replace","path":"/spec/template/spec/containers/0/args/6","value":"--cache-enabled=false"}]`,
			"-n", namespace)
		_, err := utils.Run(cmd)
		Expect(err).NotTo(HaveOccurred())

		cmd = exec.Command("kubectl", "get", "deployment", routerDeployment,
			"-o", "jsonpath={.spec.template.spec.containers[0].args}", "-n", namespace)
		output, err := utils.Run(cmd)
		Expect(err).NotTo(HaveOccurred())
		Expect(output).To(ContainSubstring("--cache-enabled=false"))
		Expect(output).NotTo(ContainSubstring("--cache-enabled=true"))

		_, err = utils.Run(exec.Command("kubectl", "rollout", "status",
			"deployment/"+routerDeployment, "-n", namespace, "--timeout=2m"))
		Expect(err).NotTo(HaveOccurred())

		cmd = exec.Command("kubectl", "get", "pods",
			"-l", "app.kubernetes.io/name=sandbox-router",
			"-o", "json", "-n", namespace)
		output, err = utils.Run(cmd)
		Expect(err).NotTo(HaveOccurred())
		Expect(output).To(ContainSubstring("--cache-enabled=false"))
		Expect(output).NotTo(ContainSubstring("--cache-enabled=true"))

		By("waiting for the sandbox-router Deployment and Service endpoints")
		verifyEndpoints := func(g Gomega) {
			cmd := exec.Command("kubectl", "get", "deployment", routerDeployment,
				"-o", "jsonpath={.status.readyReplicas}", "-n", namespace)
			output, err := utils.Run(cmd)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(strings.TrimSpace(output)).To(Equal("2"))

			cmd = exec.Command("kubectl", "get", "endpoints", routerServiceName,
				"-o", "jsonpath={.subsets[*].addresses[*].ip}", "-n", namespace)
			output, err = utils.Run(cmd)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(strings.TrimSpace(output)).NotTo(BeEmpty())
		}
		Eventually(verifyEndpoints).Should(Succeed())

		By("creating a Sandbox backend")
		const sandboxManifest = `apiVersion: agents.x-k8s.io/v1beta1
kind: Sandbox
metadata:
  name: olm-router-service-e2e
spec:
  service: true
  podTemplate:
    spec:
      containers:
      - name: app
        image: registry.k8s.io/e2e-test-images/agnhost:2.53
        args:
        - netexec
        - --http-port=8000
        - --udp-port=-1
        - --http-override=/hostname
        ports:
        - name: http
          containerPort: 8000
`
		cmd = exec.Command("kubectl", "apply", "-f", "-", "-n", namespace)
		cmd.Stdin = strings.NewReader(sandboxManifest)
		_, err = utils.Run(cmd)
		Expect(err).NotTo(HaveOccurred())

		DeferCleanup(func() {
			cmd := exec.Command("kubectl", "delete", "sandbox", routerBackendName,
				"-n", namespace, "--ignore-not-found")
			_, _ = utils.Run(cmd)
		})

		cmd = exec.Command("kubectl", "wait", "--for=condition=Ready",
			"sandbox/"+routerBackendName, "-n", namespace, "--timeout=2m")
		_, err = utils.Run(cmd)
		Expect(err).NotTo(HaveOccurred())

		By("calling the backend through sandbox-router-svc")
		_, _ = utils.Run(exec.Command("kubectl", "delete", "pod", "curl-router",
			"-n", namespace, "--ignore-not-found"))
		routerURL := fmt.Sprintf("http://%s.%s.svc.cluster.local:8080/hostname",
			routerServiceName, namespace)
		curlCommand := fmt.Sprintf(
			"curl -fsS --connect-timeout 5 --max-time 15 "+
				"-H 'X-Sandbox-ID: %s' "+
				"-H 'X-Sandbox-Namespace: %s' "+
				"-H 'X-Sandbox-Port: 8000' %s | grep -q .",
			routerBackendName, namespace, routerURL)
		cmd = exec.Command("kubectl", "run", "curl-router", "--restart=Never",
			"--namespace", namespace, "--image=curlimages/curl:8.8.0",
			"--command", "--", "/bin/sh", "-c", curlCommand)
		_, err = utils.Run(cmd)
		Expect(err).NotTo(HaveOccurred())

		verifyCurlSucceeded := func(g Gomega) {
			cmd := exec.Command("kubectl", "get", "pod", "curl-router",
				"-o", "jsonpath={.status.phase}", "-n", namespace)
			output, err := utils.Run(cmd)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(output).To(Equal("Succeeded"))
		}
		Eventually(verifyCurlSucceeded).Should(Succeed())
	})
})
