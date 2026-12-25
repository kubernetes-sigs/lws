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
	"strconv"
	"testing"

	"github.com/google/go-cmp/cmp"
	corev1 "k8s.io/api/core/v1"
	disaggregatedset "sigs.k8s.io/lws/api/disaggregatedset/v1"
	"sigs.k8s.io/lws/test/wrappers"
)

func TestContainerRestarted(t *testing.T) {
	tests := []struct {
		name                     string
		pod                      corev1.Pod
		expectRestartedContainer bool
	}{
		{
			name: "Pod in running phase, InitContainerStatuses has restart count > 0",
			pod: corev1.Pod{
				Status: corev1.PodStatus{
					Phase: corev1.PodRunning,
					InitContainerStatuses: []corev1.ContainerStatus{{
						RestartCount: 1,
					}},
				},
			},
			expectRestartedContainer: true,
		},
		{
			name: "Pod in pending phase, InitContainerStatuses has restart count > 0",
			pod: corev1.Pod{
				Status: corev1.PodStatus{
					Phase: corev1.PodPending,
					InitContainerStatuses: []corev1.ContainerStatus{{
						RestartCount: 1,
					}},
				},
			},
			expectRestartedContainer: true,
		},
		{
			name: "Pod in running phase, ContainerStatuses has restart count > 0",
			pod: corev1.Pod{
				Status: corev1.PodStatus{
					Phase: corev1.PodRunning,
					ContainerStatuses: []corev1.ContainerStatus{{
						RestartCount: 1,
					}},
				},
			},
			expectRestartedContainer: true,
		},
		{
			name: "Pod in Failed status",
			pod: corev1.Pod{
				Status: corev1.PodStatus{
					Phase: corev1.PodFailed,
				},
			},
		},
		{
			name: "Pod in running phase, InitContainerStatuses has restart count = 0, ContainerStatuses = 0",
			pod: corev1.Pod{
				Status: corev1.PodStatus{
					Phase: corev1.PodRunning,
					InitContainerStatuses: []corev1.ContainerStatus{{
						RestartCount: 0,
					}},
					ContainerStatuses: []corev1.ContainerStatus{{
						RestartCount: 0,
					}},
				},
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			containerRestarted := ContainerRestarted(tc.pod)
			if containerRestarted != tc.expectRestartedContainer {
				t.Errorf("Expected value %t, got %t", tc.expectRestartedContainer, containerRestarted)
			}
		})
	}
}

func TestPodFailedAndPodTerminal(t *testing.T) {
	tests := []struct {
		name         string
		phase        corev1.PodPhase
		wantFailed   bool
		wantTerminal bool
	}{
		{name: "Pending", phase: corev1.PodPending},
		{name: "Running", phase: corev1.PodRunning},
		{name: "Failed", phase: corev1.PodFailed, wantFailed: true, wantTerminal: true},
		{name: "Succeeded", phase: corev1.PodSucceeded, wantFailed: false, wantTerminal: true},
		{name: "Unknown", phase: corev1.PodUnknown},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			pod := corev1.Pod{Status: corev1.PodStatus{Phase: tc.phase}}
			if got := PodFailed(pod); got != tc.wantFailed {
				t.Errorf("PodFailed() = %t, want %t", got, tc.wantFailed)
			}
			if got := PodTerminal(pod); got != tc.wantTerminal {
				t.Errorf("PodTerminal() = %t, want %t", got, tc.wantTerminal)
			}
		})
	}
}

func TestAddLWSVariables(t *testing.T) {
	tests := []struct {
		name                     string
		pod                      *corev1.Pod
		expectedLwsLeaderAddress string
		expectedGroupSize        int
		expectedWorkerIndex      string
	}{
		{
			name:                     "Leader pod",
			pod:                      wrappers.MakePodWithLabels("test-sample", "0", "0", "default", 3),
			expectedLwsLeaderAddress: "test-sample-0.test-sample.default",
			expectedGroupSize:        3,
			expectedWorkerIndex:      "0",
		},
		{
			name:                     "Worker pod",
			pod:                      wrappers.MakePodWithLabels("test-sample", "0", "1", "default", 3),
			expectedLwsLeaderAddress: "test-sample-0.test-sample.default",
			expectedGroupSize:        3,
			expectedWorkerIndex:      "1",
		},
		{
			name:                     "Leader pod, group 1",
			pod:                      wrappers.MakePodWithLabels("test-sample", "1", "0", "default", 2),
			expectedLwsLeaderAddress: "test-sample-1.test-sample.default",
			expectedGroupSize:        2,
			expectedWorkerIndex:      "0",
		},
		{
			name:                     "Worker pod, group 1",
			pod:                      wrappers.MakePodWithLabels("test-sample", "1", "3", "default", 2),
			expectedLwsLeaderAddress: "test-sample-1.test-sample.default",
			expectedGroupSize:        2,
			expectedWorkerIndex:      "3",
		},
		{
			name:                     "Leader pod, group 1, non-default namespace",
			pod:                      wrappers.MakePodWithLabels("test-sample", "1", "3", "lws", 2),
			expectedLwsLeaderAddress: "test-sample-1.test-sample.lws",
			expectedGroupSize:        2,
			expectedWorkerIndex:      "3",
		},
		{
			name:                     "Worker pod, group 1, non-default namespace",
			pod:                      wrappers.MakePodWithLabels("test-sample", "1", "3", "lws", 2),
			expectedLwsLeaderAddress: "test-sample-1.test-sample.lws",
			expectedGroupSize:        2,
			expectedWorkerIndex:      "3",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := AddLWSVariables(tc.pod, tc.expectedLwsLeaderAddress)
			if err != nil {
				t.Fatalf("Error parsing parent: %s", err.Error())
			}
			containers := append(tc.pod.Spec.Containers, tc.pod.Spec.InitContainers...)
			if len(containers) == 0 {
				t.Fatalf("No containers in podSpec %+v", tc.pod.Spec)
			}

			for _, container := range containers {
				if len(container.Env) == 0 {
					t.Errorf("Failed to add LWS Variables to container %+v", container)
				}

				envVar := container.Env[0]
				if diff := cmp.Diff(envVar.Value, tc.expectedLwsLeaderAddress); diff != "" {
					t.Errorf("Unexpected lws leader address %s", diff)
				}
				envVar = container.Env[1]
				if diff := cmp.Diff(envVar.Value, strconv.Itoa(tc.expectedGroupSize)); diff != "" {
					t.Errorf("Unexpected lws group size %s", diff)
				}
				envVar = container.Env[2]
				if diff := cmp.Diff(envVar.Value, tc.expectedWorkerIndex); diff != "" {
					t.Errorf("Unexpected lws worker index %s", diff)
				}
			}
		})
	}
}

func TestAddDisaggregatedSetVariables(t *testing.T) {
	pod := wrappers.MakePodWithLabels("test-sample-0-abcd1234-prefill", "0", "1", "default", 2)
	pod.Labels[disaggregatedset.SetNameLabelKey] = "test-sample"
	pod.Labels[disaggregatedset.RoleLabelKey] = "prefill"
	pod.Labels[disaggregatedset.SliceLabelKey] = "0"
	pod.Labels[disaggregatedset.RevisionLabelKey] = "abcd1234"

	AddDisaggregatedSetVariables(pod)

	want := map[string]string{
		disaggregatedset.SetNameEnv:  "test-sample",
		disaggregatedset.RoleEnv:     "prefill",
		disaggregatedset.SliceEnv:    "0",
		disaggregatedset.RevisionEnv: "abcd1234",
	}
	containers := append(pod.Spec.Containers, pod.Spec.InitContainers...)
	for _, container := range containers {
		for name, value := range want {
			found, got := GetEnvVarValueIfInContainer(&container, name)
			if !found {
				t.Errorf("container %q is missing %s", container.Name, name)
			} else if got != value {
				t.Errorf("container %q has %s=%q, want %q", container.Name, name, got, value)
			}
		}
	}
}

func TestAddDisaggregatedSetVariablesSkipsStandaloneLWS(t *testing.T) {
	pod := wrappers.MakePodWithLabels("test-sample", "0", "1", "default", 2)
	want := pod.DeepCopy()

	AddDisaggregatedSetVariables(pod)

	if diff := cmp.Diff(want.Spec, pod.Spec); diff != "" {
		t.Errorf("standalone LWS Pod spec changed (-want,+got):\n%s", diff)
	}
}

func TestGetEnvVarIfInContainer(t *testing.T) {
	tests := []struct {
		name             string
		container        corev1.Container
		envVarName       string
		expectEnvVar     bool
		expectedEnvValue string
	}{
		{
			name: "Container contains the environment variable, returns correct value",
			container: corev1.Container{
				Name: "test",
				Env: []corev1.EnvVar{
					{
						Name:  "PROCESS_PORT",
						Value: "8776",
					},
					{
						Name:  "PROCESS_ID",
						Value: "1",
					},
				},
			},
			envVarName:       "PROCESS_PORT",
			expectEnvVar:     true,
			expectedEnvValue: "8776",
		},
		{
			name: "Container does not contain the environment variable, returns empty string",
			container: corev1.Container{
				Name: "test",
				Env: []corev1.EnvVar{
					{
						Name:  "PROCESS_ADDRESSES",
						Value: "lws-default.0",
					},
					{
						Name:  "PROCESS_ID",
						Value: "1",
					},
				},
			},
			envVarName:       "PROCESS_PORT",
			expectEnvVar:     false,
			expectedEnvValue: "",
		},
		{
			name: "Container does not contain any environment variable, returns empty string",
			container: corev1.Container{
				Name: "test",
			},
			envVarName:       "PROCESS_PORT",
			expectEnvVar:     false,
			expectedEnvValue: "",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			envVarInContainer, envVarValue := GetEnvVarValueIfInContainer(&tc.container, tc.envVarName)
			if envVarInContainer != tc.expectEnvVar {
				t.Errorf("Unexpected env var in container, %s with value %s", tc.envVarName, envVarValue)
			}
			if envVarValue != tc.expectedEnvValue {
				t.Errorf("Unexpected env var value, got: %s, expected: %s", envVarValue, tc.expectedEnvValue)
			}
		})
	}
}
