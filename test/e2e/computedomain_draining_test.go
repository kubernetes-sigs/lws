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
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"sigs.k8s.io/lws/pkg/computedomain"
)

func TestComputeDomainDraining(t *testing.T) {
	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{corev1.AddToScheme, resourcev1.AddToScheme, computedomain.AddToScheme} {
		if err := add(scheme); err != nil {
			t.Fatal(err)
		}
	}
	originalClient := k8sClient
	t.Cleanup(func() { k8sClient = originalClient })

	for _, tc := range []struct {
		name           string
		markers        [2]bool
		missingDomain  bool
		deletingDomain bool
		execError      bool
		wantFailure    string
	}{
		{name: "both pods draining", markers: [2]bool{true, true}},
		{name: "another pod awaits preStop", markers: [2]bool{true, false}},
		{name: "no pod entered preStop", wantFailure: "a participating Pod must have entered preStop"},
		{name: "pending pod lost its domain", markers: [2]bool{true, false}, missingDomain: true, wantFailure: "not found"},
		{name: "pending pod domain is deleting", markers: [2]bool{true, false}, deletingDomain: true, wantFailure: "a finalizer alone does not keep the domain usable"},
		{name: "pending pod exec fails", markers: [2]bool{true, false}, execError: true, wantFailure: "simulated exec failure"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			// Run the actual probe command against a separate directory per Pod.
			// This models deletion timestamps appearing before preStop's marker.
			kubectl := filepath.Join(dir, "kubectl")
			script := `#!/bin/sh
set -eu
while [ "$1" != exec ]; do shift; done
pod="$2"
while [ "$1" != -- ]; do shift; done
shift
if [ -f "$FAKE_CONTAINER_DIR/$pod/exec-error" ]; then
    echo 'simulated exec failure' >&2
    exit 1
fi
for arg do
    shift
    arg=$(printf '%s' "$arg" | sed "s#/tmp/draining#$FAKE_CONTAINER_DIR/$pod/draining#g")
    set -- "$@" "$arg"
done
echo 'simulated kubectl warning' >&2
exec "$@"
`
			if err := os.WriteFile(kubectl, []byte(script), 0o755); err != nil {
				t.Fatal(err)
			}
			t.Setenv("KUBECTL", kubectl)
			t.Setenv("KUBECONFIG", filepath.Join(dir, "kubeconfig"))
			t.Setenv("FAKE_CONTAINER_DIR", dir)

			var bindings []computeDomainBinding
			var objects []client.Object
			for i, marker := range tc.markers {
				name := fmt.Sprintf("pod-%d", i)
				metadata := metav1.ObjectMeta{Name: name, Namespace: "test", UID: types.UID(name)}
				now := metav1.Now()
				b := computeDomainBinding{
					Pod: corev1.Pod{ObjectMeta: metadata, Status: corev1.PodStatus{
						ContainerStatuses: []corev1.ContainerStatus{{Name: "app", State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}}},
					}},
					Domain:   computedomain.ComputeDomain{ObjectMeta: metadata},
					Template: resourcev1.ResourceClaimTemplate{ObjectMeta: metadata},
					Claim: resourcev1.ResourceClaim{ObjectMeta: metadata, Status: resourcev1.ResourceClaimStatus{
						Allocation:  &resourcev1.AllocationResult{},
						ReservedFor: []resourcev1.ResourceClaimConsumerReference{{UID: metadata.UID}},
					}},
				}
				bindings = append(bindings, b)
				b.Pod.DeletionTimestamp = &now
				b.Pod.Finalizers = []string{"test.example/retain"}
				objects = append(objects, &b.Pod, &b.Template, &b.Claim)
				if i == 1 && tc.deletingDomain {
					b.Domain.DeletionTimestamp = &now
					b.Domain.Finalizers = []string{"test.example/retain"}
				}
				if i != 1 || !tc.missingDomain {
					objects = append(objects, &b.Domain)
				}
				podDir := filepath.Join(dir, name)
				if err := os.Mkdir(podDir, 0o755); err != nil {
					t.Fatal(err)
				}
				for file, create := range map[string]bool{"draining": marker, "exec-error": i == 1 && tc.execError} {
					if create {
						if err := os.WriteFile(filepath.Join(podDir, file), nil, 0o600); err != nil {
							t.Fatal(err)
						}
					}
				}
			}
			k8sClient = fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).Build()
			var failures []string
			g := gomega.NewGomega(func(message string, _ ...int) { failures = append(failures, message) })
			expectComputeDomainDraining(context.Background(), g, bindings)
			if tc.wantFailure == "" {
				if len(failures) != 0 {
					t.Fatalf("unexpected failures: %s", strings.Join(failures, "\n"))
				}
			} else if !strings.Contains(strings.Join(failures, "\n"), tc.wantFailure) {
				t.Fatalf("expected failure containing %q, got %v", tc.wantFailure, failures)
			}
		})
	}
}
