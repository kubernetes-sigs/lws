/*
Copyright 2023.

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

package pod

import (
	"fmt"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/klog/v2"

	disaggregatedset "sigs.k8s.io/lws/api/disaggregatedset/v1"
	leaderworkerset "sigs.k8s.io/lws/api/leaderworkerset/v1"
)

// ContainerRestarted return true when there is any container in the pod that gets restarted
func ContainerRestarted(pod corev1.Pod) bool {
	if pod.Status.Phase == corev1.PodRunning || pod.Status.Phase == corev1.PodPending {
		for j := range pod.Status.InitContainerStatuses {
			stat := pod.Status.InitContainerStatuses[j]
			if stat.RestartCount > 0 {
				return true
			}
		}
		for j := range pod.Status.ContainerStatuses {
			stat := pod.Status.ContainerStatuses[j]
			if stat.RestartCount > 0 {
				return true
			}
		}
	}
	return false
}

// PodDeleted checks if the worker pod has been deleted
func PodDeleted(pod corev1.Pod) bool {
	return pod.DeletionTimestamp != nil
}

// PodFailed reports whether the pod is in the terminal Failed phase.
func PodFailed(pod corev1.Pod) bool {
	return pod.Status.Phase == corev1.PodFailed
}

// PodTerminal reports whether the pod has reached a terminal phase (Failed or Succeeded).
func PodTerminal(pod corev1.Pod) bool {
	return pod.Status.Phase == corev1.PodFailed || pod.Status.Phase == corev1.PodSucceeded
}

// LeaderPod check is the pod is a leader pod
// HasSchedulingGate reports whether the pod still carries the named scheduling gate.
func HasSchedulingGate(pod *corev1.Pod, name string) bool {
	for _, gate := range pod.Spec.SchedulingGates {
		if gate.Name == name {
			return true
		}
	}
	return false
}

// PodUnschedulable reports whether the scheduler tried and failed to place the
// pod. A pod held by a scheduling gate has not been tried yet and does not count.
func PodUnschedulable(pod corev1.Pod) bool {
	_, condition := GetPodCondition(&pod.Status, corev1.PodScheduled)
	return condition != nil && condition.Status == corev1.ConditionFalse && condition.Reason != corev1.PodReasonSchedulingGated
}

func LeaderPod(pod corev1.Pod) bool {
	return pod.Labels[leaderworkerset.WorkerIndexLabelKey] == "0"
}

// PodRunningAndReady checks if the pod condition is running and marked as ready.
func PodRunningAndReady(pod corev1.Pod) bool {
	return pod.Status.Phase == corev1.PodRunning && podReady(pod)
}

func podReady(pod corev1.Pod) bool {
	return podReadyConditionTrue(pod.Status)
}

func podReadyConditionTrue(status corev1.PodStatus) bool {
	condition := getPodReadyCondition(status)
	return condition != nil && condition.Status == corev1.ConditionTrue
}

func getPodReadyCondition(status corev1.PodStatus) *corev1.PodCondition {
	_, condition := getPodCondition(&status, corev1.PodReady)
	return condition
}

func getPodCondition(status *corev1.PodStatus, conditionType corev1.PodConditionType) (int, *corev1.PodCondition) {
	if status == nil {
		return -1, nil
	}
	return getPodConditionFromList(status.Conditions, conditionType)
}

func getPodConditionFromList(conditions []corev1.PodCondition, conditionType corev1.PodConditionType) (int, *corev1.PodCondition) {
	if conditions == nil {
		return -1, nil
	}
	for i := range conditions {
		if conditions[i].Type == conditionType {
			return i, &conditions[i]
		}
	}
	return -1, nil
}

func GetEnvVarValueIfInContainer(c *corev1.Container, envVarName string) (bool, string) {
	for _, env := range c.Env {
		if envVarName == env.Name {
			return true, env.Value
		}
	}
	return false, ""
}

// addEnvVarsIfNotExists adds env vars to the container if they don't already exist.
// It takes a slice of existing env vars and appends new env vars to the beginning of it,
// ensuring that the 'firstEnv' and 'e' env vars maintain their order at the front.
// The function then adds any existing env vars from 'c.Env' that are not in 'e' to the newEnvVars slice.
func addEnvVarsIfNotExists(c *corev1.Container, firstEnv corev1.EnvVar, e ...corev1.EnvVar) {
	envMap := make(map[string]struct{})
	newEnvVars := make([]corev1.EnvVar, 0, len(c.Env)+len(e)+1)

	// Add firstEnv to the beginning of the newEnvVars slice
	newEnvVars = append(newEnvVars, firstEnv)
	envMap[firstEnv.Name] = struct{}{}

	for _, env := range e {
		newEnvVars = append(newEnvVars, env)
		envMap[env.Name] = struct{}{}
	}

	// Add existing env vars from c.Env that are not already added
	for _, env := range c.Env {
		if _, exists := envMap[env.Name]; !exists {
			newEnvVars = append(newEnvVars, env)
			envMap[env.Name] = struct{}{}
		}
	}
	c.Env = newEnvVars
}

func addEnvVarsToPod(pod *corev1.Pod, envVars ...corev1.EnvVar) {
	if len(envVars) == 0 {
		return
	}
	for i := range pod.Spec.Containers {
		addEnvVarsIfNotExists(&pod.Spec.Containers[i], envVars[0], envVars[1:]...)
	}
	for i := range pod.Spec.InitContainers {
		addEnvVarsIfNotExists(&pod.Spec.InitContainers[i], envVars[0], envVars[1:]...)
	}
}

// AddLWSVariables adds environment variables to every container. leaderAddress
// is the DNS address of the group's leader pod.
func AddLWSVariables(pod *corev1.Pod, leaderAddress string) error {
	leaderAddressEnvVar := corev1.EnvVar{
		Name:  leaderworkerset.LwsLeaderAddress,
		Value: leaderAddress,
	}

	size, found := pod.Annotations[leaderworkerset.SizeAnnotationKey]
	if !found {
		return fmt.Errorf("Failure constructing environment variables, no size annotation found for pod %v", klog.KObj(pod))
	}

	// The group size is assumed to be the same as the number of replicas.
	sizeEnvVar := corev1.EnvVar{
		Name:  leaderworkerset.LwsGroupSize,
		Value: size,
	}

	workerIndex, found := pod.Labels[leaderworkerset.WorkerIndexLabelKey]
	if !found {
		return fmt.Errorf("Failure constructing environment variables, no worker index label found for pod %v", klog.KObj(pod))
	}

	workerIndexEnvVar := corev1.EnvVar{
		Name:  leaderworkerset.LwsWorkerIndex,
		Value: workerIndex,
	}

	// The order of injection needs attention, see
	// https://github.com/kubernetes-sigs/lws/pull/152
	addEnvVarsToPod(pod, leaderAddressEnvVar, sizeEnvVar, workerIndexEnvVar)

	return nil
}

// AddDisaggregatedSetVariables mirrors the controller-owned DisaggregatedSet
// identity labels into every container of a child LWS Pod. Labels that are not
// present are skipped so standalone LeaderWorkerSets are unaffected.
func AddDisaggregatedSetVariables(pod *corev1.Pod) {
	labelEnvVars := []struct {
		label string
		env   string
	}{
		{label: disaggregatedset.SetNameLabelKey, env: disaggregatedset.SetNameEnv},
		{label: disaggregatedset.RoleLabelKey, env: disaggregatedset.RoleEnv},
		{label: disaggregatedset.SliceLabelKey, env: disaggregatedset.SliceEnv},
		{label: disaggregatedset.RevisionLabelKey, env: disaggregatedset.RevisionEnv},
	}

	envVars := make([]corev1.EnvVar, 0, len(labelEnvVars))
	for _, item := range labelEnvVars {
		if value, found := pod.Labels[item.label]; found {
			envVars = append(envVars, corev1.EnvVar{Name: item.env, Value: value})
		}
	}
	addEnvVarsToPod(pod, envVars...)
}

// IsPodReady returns true if a pod is ready; false otherwise.
func IsPodReady(pod *corev1.Pod) bool {
	return IsPodReadyConditionTrue(pod.Status)
}

// ContainersReady returns true if all of the pod's containers are ready,
// regardless of readiness gates.
func ContainersReady(pod *corev1.Pod) bool {
	_, condition := GetPodCondition(&pod.Status, corev1.ContainersReady)
	return condition != nil && condition.Status == corev1.ConditionTrue
}

// IsPodReadyConditionTrue returns true if a pod is ready; false otherwise.
func IsPodReadyConditionTrue(status corev1.PodStatus) bool {
	condition := GetPodReadyCondition(status)
	return condition != nil && condition.Status == corev1.ConditionTrue
}

// GetPodReadyCondition extracts the pod ready condition from the given status and returns that.
// Returns nil if the condition is not present.
func GetPodReadyCondition(status corev1.PodStatus) *corev1.PodCondition {
	_, condition := GetPodCondition(&status, corev1.PodReady)
	return condition
}

// GetPodCondition extracts the provided condition from the given status and returns that.
// Returns nil and -1 if the condition is not present, and the index of the located condition.
func GetPodCondition(status *corev1.PodStatus, conditionType corev1.PodConditionType) (int, *corev1.PodCondition) {
	if status == nil {
		return -1, nil
	}
	return GetPodConditionFromList(status.Conditions, conditionType)
}

// GetPodConditionFromList extracts the provided condition from the given list of condition and
// returns the index of the condition and the condition. Returns -1 and nil if the condition is not present.
func GetPodConditionFromList(conditions []corev1.PodCondition, conditionType corev1.PodConditionType) (int, *corev1.PodCondition) {
	if conditions == nil {
		return -1, nil
	}
	for i := range conditions {
		if conditions[i].Type == conditionType {
			return i, &conditions[i]
		}
	}
	return -1, nil
}
