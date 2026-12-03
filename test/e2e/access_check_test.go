//go:build e2e

/*
Copyright 2026 Ahmad Masry.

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
	"os/exec"
	"strconv"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/AhmadMasry/claude-self-hosted-environment-operator/test/utils"
)

const checkNamespace = "claude-e2e-check"

// accessDenied is the line the check prints for user_e2e on a list that does
// not hold it, as the stub runner reports the wrapper's exit.
const accessDenied = "wrapper exited 1: Access denied: account user_e2e is not on this self-hosted environment's access list"

// standbyRunner is the ClaudeRunner the hook creates for the pool's pre-warm
// request, and allowedStandbyRunner the one of the pool whose list holds the
// account.
const (
	standbyRunner        = "pool-e2e-order-1"
	allowedStandbyRunner = "pool-allowed-e2e-order-1"
)

func kubectlCheck(args ...string) (string, error) {
	return utils.Run(exec.Command("kubectl", append([]string{"-n", checkNamespace}, args...)...))
}

// checkPod is a runner pod of a fleet as the API server lists it.
type checkPod struct {
	name, uid, phase string
	deleting         bool
}

// fleetPods lists the runner pods of environment env.
func fleetPods(g Gomega, env string) []checkPod {
	out, err := kubectlCheck("get", "pods", "-l", "claude.cloudeng.ps/environment="+env, "-o",
		`jsonpath={range .items[*]}{.metadata.name} {.metadata.uid} {.status.phase} {.metadata.deletionTimestamp}{"\n"}{end}`)
	g.Expect(err).NotTo(HaveOccurred())
	lines := utils.GetNonEmptyLines(out)
	pods := make([]checkPod, 0, len(lines))
	for _, line := range lines {
		f := strings.Fields(line)
		g.Expect(len(f)).To(BeNumerically(">=", 3), line)
		pods = append(pods, checkPod{name: f[0], uid: f[1], phase: f[2], deleting: len(f) > 3})
	}
	return pods
}

// runnerLogs returns the runner container's log of pod, its previous run's
// included: a fleet pod's runner is restarted in place after each session
// until the operator replaces the pod. A log that cannot be read is empty.
func runnerLogs(pod string) string {
	current, _ := kubectlCheck("logs", pod, "-c", "runner")
	previous, _ := kubectlCheck("logs", pod, "-c", "runner", "--previous")
	return previous + current
}

// lockOf returns the pod name, account and refusal of the lock named uid.
func lockOf(g Gomega, uid string) (podName, account string, refused bool) {
	out, err := kubectlCheck("get", "crlock", uid, "-o", "jsonpath={.spec.podName}/{.spec.accountID}/{.spec.refused}")
	g.Expect(err).NotTo(HaveOccurred())
	f := strings.Split(strings.TrimSpace(out), "/")
	g.Expect(f).To(HaveLen(3), out)
	return f[0], f[1], f[2] == "true"
}

// expectLockTicks asserts that the lock named uid records its runner's start
// in clock ticks, as the check reads them from the pod's /proc.
func expectLockTicks(g Gomega, uid string) {
	out, err := kubectlCheck("get", "crlock", uid, "-o", "jsonpath={.spec.runnerStartTicks}")
	g.Expect(err).NotTo(HaveOccurred())
	ticks, err := strconv.ParseInt(strings.TrimSpace(out), 10, 64)
	g.Expect(err).NotTo(HaveOccurred(), "spec.runnerStartTicks %q", out)
	g.Expect(ticks).To(BeNumerically(">=", 1))
}

func expectPodGone(g Gomega, name string) {
	_, err := kubectlCheck("get", "pod", name)
	g.Expect(err).To(HaveOccurred(), "pod %s must be deleted", name)
	g.Expect(err.Error()).To(Or(ContainSubstring("NotFound"), ContainSubstring("not found")))
}

// expectAnotherPodRunning succeeds when env has a Running pod other than old.
func expectAnotherPodRunning(g Gomega, env, old string) {
	var running []string
	for _, p := range fleetPods(g, env) {
		if p.name != old && p.phase == "Running" && !p.deleting {
			running = append(running, p.name)
		}
	}
	g.Expect(running).NotTo(BeEmpty(), "a new pod of %s must be Running", env)
}

// expectManagerLogged succeeds when one line of the manager's log carries both
// msg and detail.
func expectManagerLogged(g Gomega, msg, detail string) {
	out, err := utils.Run(exec.Command("kubectl", "-n", namespace, "logs", "-l", "control-plane=controller-manager", "--tail=-1"))
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(utils.GetNonEmptyLines(out)).To(ContainElement(SatisfyAll(ContainSubstring(msg), ContainSubstring(detail))),
		"no manager log line has %q and %q", msg, detail)
}

// warningMessages returns the messages of the environment's Warning events
// with reason.
func warningMessages(g Gomega, env, reason string) string {
	out, err := kubectlCheck("get", "events", "--field-selector",
		"involvedObject.kind=ClaudeEnvironment,involvedObject.name="+env+",type=Warning,reason="+reason,
		"-o", "jsonpath={.items[*].message}")
	g.Expect(err).NotTo(HaveOccurred())
	return out
}

// accessCheckSpecs registers the specs of the access check in the pods of
// protected fixed fleets and of a protected warm pool. The stub runner takes a
// session of user_e2e and starts the check the operator installed, which
// verifies the session with the stub's decode-token, reads the list and writes
// its lock with the pod's own bound token, under the runner-locks admission
// policy that config/default deploys.
func accessCheckSpecs() {
	Context("Access check", Ordered, func() {
		BeforeAll(func() {
			_, _ = utils.Run(exec.Command("kubectl", "create", "ns", checkNamespace))
			_, err := utils.Run(exec.Command("kubectl", "label", "ns", checkNamespace,
				"pod-security.kubernetes.io/enforce=restricted", "pod-security.kubernetes.io/enforce-version=latest", "--overwrite"))
			Expect(err).NotTo(HaveOccurred())
			_, err = kubectlCheck("create", "secret", "generic", "claude-env-secret", "--from-literal=environment-secret=ccenvkey_e2e")
			Expect(err).NotTo(HaveOccurred())
			_, err = utils.Run(exec.Command("kubectl", "apply", "-f", testdataPath("access-check-fleet.yaml")))
			Expect(err).NotTo(HaveOccurred())
		})
		AfterAll(func() {
			// ClaudeRunners keep a finalizer the manager removes; see accessListSpecs.
			_, _ = kubectlCheck("delete", "clauderunners", "--all", "--wait=true", "--timeout=120s")
			_, _ = utils.Run(exec.Command("kubectl", "delete", "ns", checkNamespace, "--wait=false"))
		})

		// The suite's own failure dump covers the manager's namespace only.
		AfterEach(func() {
			if !CurrentSpecReport().Failed() {
				return
			}
			for _, args := range [][]string{
				{"get", "claudeenvironments,clauderunners,clauderunnerlocks,deployments,pods", "-o", "wide"},
				{"get", "events", "--sort-by=.lastTimestamp"},
				{"logs", "-l", "claude.cloudeng.ps/access-check=true", "-c", "runner", "--tail=40", "--prefix"},
				{"logs", "deploy/pool-orchestrator", "-c", "orchestrator", "--tail=40"},
			} {
				out, err := kubectlCheck(args...)
				_, _ = fmt.Fprintf(GinkgoWriter, "---- kubectl -n %s %s\n%s\n%v\n", checkNamespace, strings.Join(args, " "), out, err)
			}
		})

		Context("on a fixed fleet whose list holds the account", Ordered, func() {
			var sessionPod string

			It("starts the session", func() {
				Eventually(func(g Gomega) {
					var started *checkPod
					for _, p := range fleetPods(g, "allowed") {
						if !p.deleting && strings.Contains(runnerLogs(p.name), "stub-claude: started") {
							started = &p
							break
						}
					}
					g.Expect(started).NotTo(BeNil(), "no pod has started Claude yet")
					podName, account, refused := lockOf(g, started.uid)
					g.Expect(podName).To(Equal(started.name))
					g.Expect(account).To(Equal("user_e2e"))
					g.Expect(refused).To(BeFalse())
					expectLockTicks(g, started.uid)
					// Read with the pod that was picked: the operator replaces it
					// once its runner exits.
					out, err := kubectlCheck("get", "pod", started.name, "-o",
						`jsonpath={.metadata.labels.claude\.cloudeng\.ps/access-check}/{.spec.initContainers[0].name}/{.spec.initContainers[0].image}/{.spec.serviceAccountName}`)
					g.Expect(err).NotTo(HaveOccurred())
					g.Expect(strings.TrimSpace(out)).To(Equal("true/install-access-check/" + managerImage + "/allowed-runner"))
					sessionPod = started.name
				}, 3*time.Minute, 2*time.Second).Should(Succeed())
			})

			It("replaces the pod after the session", func() {
				Eventually(func(g Gomega) {
					expectPodGone(g, sessionPod)
					expectAnotherPodRunning(g, "allowed", sessionPod)
				}, 3*time.Minute, 2*time.Second).Should(Succeed())
				Eventually(func(g Gomega) {
					expectManagerLogged(g, "Replaced a runner pod whose runner has exited", `"pod":"`+sessionPod+`"`)
				}, time.Minute, 2*time.Second).Should(Succeed())
			})
		})

		Context("on a fixed fleet whose list does not hold the account", Ordered, func() {
			var refusedPod string

			It("refuses the session", func() {
				Eventually(func(g Gomega) {
					refusedPod = ""
					for _, p := range fleetPods(g, "refused") {
						if strings.Contains(runnerLogs(p.name), accessDenied) {
							refusedPod = p.name
							break
						}
					}
					g.Expect(refusedPod).NotTo(BeEmpty(), "no pod has refused the session yet")
				}, 3*time.Minute, time.Second).Should(Succeed())

				By("recording the refusal in the pod's lock")
				Eventually(func(g Gomega) {
					out, err := kubectlCheck("get", "crlock", "-l", "claude.cloudeng.ps/environment=refused", "-o",
						`jsonpath={range .items[*]}{.spec.accountID}/{.spec.refused}{"\n"}{end}`)
					g.Expect(err).NotTo(HaveOccurred())
					g.Expect(utils.GetNonEmptyLines(out)).To(ContainElement("user_e2e/true"))
				}, 3*time.Minute, time.Second).Should(Succeed())
			})

			It("replaces the pod and reports", func() {
				Eventually(func(g Gomega) {
					expectPodGone(g, refusedPod)
					expectAnotherPodRunning(g, "refused", refusedPod)
				}, 3*time.Minute, 2*time.Second).Should(Succeed())
				Eventually(func(g Gomega) {
					g.Expect(warningMessages(g, "refused", "Unauthorized")).To(ContainSubstring("replaced runner pod " + refusedPod + ": "))
				}, time.Minute, 2*time.Second).Should(Succeed())
			})
		})

		Context("on a fixed fleet whose list loses the account during a session", Ordered, func() {
			It("stops the running session", func() {
				var sessionPod string
				Eventually(func(g Gomega) {
					sessionPod = ""
					for _, p := range fleetPods(g, "revoked") {
						if p.deleting || p.phase != "Running" || !strings.Contains(runnerLogs(p.name), "stub-claude: started") {
							continue
						}
						_, account, refused := lockOf(g, p.uid)
						g.Expect(account).To(Equal("user_e2e"))
						g.Expect(refused).To(BeFalse())
						sessionPod = p.name
					}
					g.Expect(sessionPod).NotTo(BeEmpty(), "no pod is running a session yet")
				}, 3*time.Minute, 2*time.Second).Should(Succeed())

				_, err := kubectlCheck("patch", "configmap", "revoked-access", "--type=merge", "-p", `{"data":{"accounts":"user_other\n"}}`)
				Expect(err).NotTo(HaveOccurred())
				Eventually(func(g Gomega) {
					expectPodGone(g, sessionPod)
				}, time.Minute, time.Second).Should(Succeed())
				Eventually(func(g Gomega) {
					g.Expect(warningMessages(g, "revoked", "Unauthorized")).To(
						ContainSubstring("deleted runner pod " + sessionPod + ", which served session cse_e2e: account user_e2e is not on"))
				}, time.Minute, 2*time.Second).Should(Succeed())

				By("refusing the account in the next pod")
				Eventually(func(g Gomega) {
					var logs string
					for _, p := range fleetPods(g, "revoked") {
						if p.name != sessionPod {
							logs += runnerLogs(p.name)
						}
					}
					g.Expect(logs).To(ContainSubstring("Access denied"))
				}, 3*time.Minute, time.Second).Should(Succeed())
			})
		})

		Context("on a warm pool whose list does not hold the account", Ordered, func() {
			BeforeAll(func() {
				_, err := utils.Run(exec.Command("kubectl", "apply", "-f", testdataPath("access-check-pool.yaml")))
				Expect(err).NotTo(HaveOccurred())
			})

			It("creates a standby runner", func() {
				Eventually(func(g Gomega) {
					out, err := kubectlCheck("get", "clauderunner", standbyRunner, "-o", "jsonpath={.spec.standby}")
					g.Expect(err).NotTo(HaveOccurred())
					g.Expect(strings.TrimSpace(out)).To(Equal("true"))
					out, err = kubectlCheck("get", "pod", standbyRunner, "-o", `jsonpath={.metadata.labels.claude\.cloudeng\.ps/access-check}`)
					g.Expect(err).NotTo(HaveOccurred())
					g.Expect(strings.TrimSpace(out)).To(Equal("true"))
				}, 3*time.Minute, 2*time.Second).Should(Succeed())
			})

			It("ends it Unauthorized", func() {
				Eventually(func(g Gomega) {
					out, err := kubectlCheck("get", "clauderunner", standbyRunner, "-o", "jsonpath={.status.phase}/{.status.reason}")
					g.Expect(err).NotTo(HaveOccurred())
					g.Expect(strings.TrimSpace(out)).To(Equal("Failed/Unauthorized"))
				}, 3*time.Minute, 2*time.Second).Should(Succeed())
				out, err := kubectlCheck("get", "clauderunner", standbyRunner, "-o", "jsonpath={.status.message}")
				Expect(err).NotTo(HaveOccurred())
				Expect(out).To(ContainSubstring("the access check refused session cse_e2e (account user_e2e)"))
				Expect(runnerLogs(standbyRunner)).To(ContainSubstring(accessDenied))
			})
		})

		Context("on a warm pool whose list holds the account", Ordered, func() {
			BeforeAll(func() {
				// The stub orchestrator always sends order e2e-order-1, and a
				// work-order Secret is named after the order in the namespace:
				// the first pool goes before this one starts.
				_, err := kubectlCheck("delete", "claudeenvironment", "pool", "--ignore-not-found", "--wait=true", "--timeout=120s")
				Expect(err).NotTo(HaveOccurred())
				_, err = kubectlCheck("delete", "clauderunner", standbyRunner, "--ignore-not-found", "--wait=true", "--timeout=120s")
				Expect(err).NotTo(HaveOccurred())
				_, err = kubectlCheck("delete", "secret", "e2e-order-1-work-order", "--ignore-not-found", "--wait=true", "--timeout=120s")
				Expect(err).NotTo(HaveOccurred())
				_, err = utils.Run(exec.Command("kubectl", "apply", "-f", testdataPath("access-check-pool-allowed.yaml")))
				Expect(err).NotTo(HaveOccurred())
			})

			It("starts the session on a standby runner", func() {
				Eventually(func(g Gomega) {
					out, err := kubectlCheck("get", "clauderunner", allowedStandbyRunner, "-o", "jsonpath={.spec.standby}")
					g.Expect(err).NotTo(HaveOccurred())
					g.Expect(strings.TrimSpace(out)).To(Equal("true"))
					g.Expect(runnerLogs(allowedStandbyRunner)).To(ContainSubstring("stub-claude: started"))
					uid, err := kubectlCheck("get", "pod", allowedStandbyRunner, "-o", "jsonpath={.metadata.uid}")
					g.Expect(err).NotTo(HaveOccurred())
					podName, account, refused := lockOf(g, strings.TrimSpace(uid))
					g.Expect(podName).To(Equal(allowedStandbyRunner))
					g.Expect(account).To(Equal("user_e2e"))
					g.Expect(refused).To(BeFalse())
					expectLockTicks(g, strings.TrimSpace(uid))
				}, 3*time.Minute, 2*time.Second).Should(Succeed())
			})

			It("stops it when the account is removed", func() {
				_, err := kubectlCheck("patch", "configmap", "pool-allowed-access", "--type=merge", "-p", `{"data":{"accounts":"user_other\n"}}`)
				Expect(err).NotTo(HaveOccurred())
				Eventually(func(g Gomega) {
					out, err := kubectlCheck("get", "clauderunner", allowedStandbyRunner, "-o", "jsonpath={.status.phase}/{.status.reason}")
					g.Expect(err).NotTo(HaveOccurred())
					g.Expect(strings.TrimSpace(out)).To(Equal("Failed/Unauthorized"))
				}, time.Minute, time.Second).Should(Succeed())
				Eventually(func(g Gomega) {
					expectPodGone(g, allowedStandbyRunner)
				}, time.Minute, time.Second).Should(Succeed())
			})
		})
	})
}
