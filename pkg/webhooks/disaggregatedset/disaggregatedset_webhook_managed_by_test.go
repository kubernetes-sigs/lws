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

package disaggregatedset

import (
	"context"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"

	disaggv1 "sigs.k8s.io/lws/api/disaggregatedset/v1"
	leaderworkerset "sigs.k8s.io/lws/api/leaderworkerset/v1"
)

func managedByTestObj(managedBy *string) *disaggv1.DisaggregatedSet {
	return &disaggv1.DisaggregatedSet{
		ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "default"},
		Spec: disaggv1.DisaggregatedSetSpec{
			ManagedBy: managedBy,
			Roles: []disaggv1.DisaggregatedRoleSpec{
				{
					Name: "prefill",
					LeaderWorkerSetTemplateSpec: leaderworkerset.LeaderWorkerSetTemplateSpec{
						Spec: leaderworkerset.LeaderWorkerSetSpec{Replicas: ptr.To(int32(2))},
					},
				},
				{
					Name: "decode",
					LeaderWorkerSetTemplateSpec: leaderworkerset.LeaderWorkerSetTemplateSpec{
						Spec: leaderworkerset.LeaderWorkerSetSpec{Replicas: ptr.To(int32(2))},
					},
				},
			},
		},
	}
}

func TestValidateCreateManagedBy(t *testing.T) {
	webhook := &DisaggregatedSetWebhook{}
	tests := []struct {
		name      string
		managedBy *string
		errorMsg  string
	}{
		{name: "unset"},
		{name: "reserved controller name", managedBy: ptr.To(disaggv1.DisaggregatedSetControllerName)},
		{name: "external controller", managedBy: ptr.To("kueue.x-k8s.io/multikueue")},
		{name: "empty", managedBy: ptr.To(""), errorMsg: "spec.managedBy"},
		{name: "not domain-prefixed", managedBy: ptr.To("multikueue"), errorMsg: "spec.managedBy"},
		{name: "invalid domain", managedBy: ptr.To("Kueue_IO/multikueue"), errorMsg: "spec.managedBy"},
		{name: "63 characters", managedBy: ptr.To("example.com/" + strings.Repeat("a", 51))},
		{name: "64 characters", managedBy: ptr.To("example.com/" + strings.Repeat("a", 52)), errorMsg: "may not be more than 63 bytes"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := webhook.ValidateCreate(context.Background(), managedByTestObj(tc.managedBy))
			if tc.errorMsg == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, tc.errorMsg)
		})
	}
}

func TestValidateUpdateManagedByImmutable(t *testing.T) {
	webhook := &DisaggregatedSetWebhook{}
	tests := []struct {
		name      string
		old, new  *string
		expectErr bool
	}{
		{name: "unset stays unset"},
		{name: "external value unchanged", old: ptr.To("kueue.x-k8s.io/multikueue"), new: ptr.To("kueue.x-k8s.io/multikueue")},
		{name: "set on update", new: ptr.To("kueue.x-k8s.io/multikueue"), expectErr: true},
		{name: "removed on update", old: ptr.To("kueue.x-k8s.io/multikueue"), expectErr: true},
		{name: "changed on update", old: ptr.To("kueue.x-k8s.io/multikueue"), new: ptr.To(disaggv1.DisaggregatedSetControllerName), expectErr: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := webhook.ValidateUpdate(context.Background(), managedByTestObj(tc.old), managedByTestObj(tc.new))
			if !tc.expectErr {
				require.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, "spec.managedBy")
			require.ErrorContains(t, err, "field is immutable")
		})
	}
}
