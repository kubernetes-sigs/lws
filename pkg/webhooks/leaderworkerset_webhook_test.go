/*
Copyright 2024.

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

package webhooks

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	schedulingv1alpha3 "k8s.io/api/scheduling/v1alpha3"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/apimachinery/pkg/util/validation/field"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	v1 "sigs.k8s.io/lws/api/leaderworkerset/v1"
	"sigs.k8s.io/lws/pkg/schedulerprovider"
	accelerator "sigs.k8s.io/lws/pkg/utils/accelerators"
	"sigs.k8s.io/lws/test/wrappers"
)

func TestVolcanoTopologyAdmission(t *testing.T) {
	tierKey := schedulerprovider.VolcanoNetworkTopologyTierAnnotationKey
	modeKey := schedulerprovider.VolcanoNetworkTopologyModeAnnotationKey
	for _, tc := range []struct {
		name        string
		provider    schedulerprovider.ProviderType
		old         map[string]string
		annotations map[string]string
		wantError   bool
	}{
		{name: "no topology", provider: schedulerprovider.Volcano},
		{name: "valid tier", provider: schedulerprovider.Volcano, annotations: map[string]string{tierKey: "1"}},
		{name: "invalid tier on create", provider: schedulerprovider.Volcano, annotations: map[string]string{tierKey: "rack"}, wantError: true},
		{name: "provider disabled", annotations: map[string]string{tierKey: "rack"}},
		{name: "other provider", provider: schedulerprovider.Kubernetes, annotations: map[string]string{tierKey: "rack"}},
		{
			name: "unchanged invalid annotations allow scaling", provider: schedulerprovider.Volcano,
			old: map[string]string{tierKey: "rack"}, annotations: map[string]string{tierKey: "rack", "example.com/note": "updated"},
		},
		{
			name: "changed invalid tier is rejected", provider: schedulerprovider.Volcano,
			old: map[string]string{tierKey: "rack"}, annotations: map[string]string{tierKey: "invalid"}, wantError: true,
		},
		{
			name: "invalid mode on update", provider: schedulerprovider.Volcano,
			old: map[string]string{tierKey: "1"}, annotations: map[string]string{tierKey: "1", modeKey: "invalid"}, wantError: true,
		},
		{
			name: "adding an empty tier is rejected", provider: schedulerprovider.Volcano,
			old: map[string]string{}, annotations: map[string]string{tierKey: ""}, wantError: true,
		},
		{
			name: "correcting an invalid tier", provider: schedulerprovider.Volcano,
			old: map[string]string{tierKey: "rack"}, annotations: map[string]string{tierKey: "2"},
		},
		{
			name: "removing topology annotations", provider: schedulerprovider.Volcano,
			old: map[string]string{tierKey: "rack", modeKey: "invalid"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			hook := &LeaderWorkerSetWebhook{SchedulerProvider: tc.provider}
			lws := wrappers.BuildLeaderWorkerSet("default").Obj()
			if err := hook.Default(ctx, lws); err != nil {
				t.Fatal(err)
			}
			lws.Annotations = tc.annotations
			var err error
			if tc.old == nil {
				_, err = hook.ValidateCreate(ctx, lws)
			} else {
				oldLws := lws.DeepCopy()
				oldLws.Annotations = tc.old
				lws.Spec.Replicas = ptr.To[int32](0)
				_, err = hook.ValidateUpdate(ctx, oldLws, lws)
			}
			if (err != nil) != tc.wantError {
				t.Fatalf("validation error = %v, want error = %v", err, tc.wantError)
			}
			if err != nil && !strings.Contains(err.Error(), "metadata.annotations") {
				t.Fatalf("expected an annotation validation error, got %v", err)
			}
		})
	}
}

func TestGetPercentValue(t *testing.T) {
	tests := []struct {
		name           string
		input          intstr.IntOrString
		wantOutputVal  int
		wantOutputBool bool
	}{
		{
			name: "input type int",
			input: intstr.IntOrString{
				Type:   0,
				IntVal: 1,
			},
			wantOutputVal:  0,
			wantOutputBool: false,
		},
		{
			name: "input type string - invalid format",
			input: intstr.IntOrString{
				Type:   1,
				StrVal: "1",
			},
			wantOutputVal:  0,
			wantOutputBool: false,
		},
		{
			name: "input type string - valid format",
			input: intstr.IntOrString{
				Type:   1,
				StrVal: "1%",
			},
			wantOutputVal:  1,
			wantOutputBool: true,
		},
		{
			name: "input type string - valid format",
			input: intstr.IntOrString{
				Type:   1,
				StrVal: "101%",
			},
			wantOutputVal:  101,
			wantOutputBool: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			outputVal, outputBool := getPercentValue(tc.input)
			if diff := cmp.Diff(tc.wantOutputVal, outputVal); diff != "" {
				t.Errorf("unexpected result: (-want, +got) %s", diff)
			}
			if diff := cmp.Diff(tc.wantOutputBool, outputBool); diff != "" {
				t.Errorf("unexpected result: (-want, +got) %s", diff)
			}
		})
	}
}

func TestValidateNonnegativeOrZeroField(t *testing.T) {
	tests := []struct {
		name       string
		input      int64
		wantOutput field.ErrorList
	}{
		{
			name:  "input less than 0",
			input: -1,
			wantOutput: []*field.Error{
				{
					Type:     field.ErrorTypeInvalid,
					Field:    "test",
					BadValue: int64(-1),
					Detail:   "must be greater than or equal to 0",
				},
			},
		},
		{
			name:       "input equal to 0",
			input:      0,
			wantOutput: []*field.Error{},
		},
		{
			name:       "input greater than 0",
			input:      1,
			wantOutput: []*field.Error{},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			testPath := field.NewPath("test")
			output := validateNonnegativeField(tc.input, testPath)
			if diff := cmp.Diff(tc.wantOutput, output); diff != "" {
				t.Errorf("unexpected result: (-want, +got) %s", diff)
			}
		})
	}
}

func TestIsNotMoreThan100Percent(t *testing.T) {
	tests := []struct {
		name       string
		input      intstr.IntOrString
		wantErr    string
		wantOutput field.ErrorList
	}{
		{
			name: "invalid input",
			input: intstr.IntOrString{
				Type:   0,
				IntVal: 1,
			},
			wantOutput: nil,
		},
		{
			name: "valid input - greater than 100",
			input: intstr.IntOrString{
				Type:   1,
				StrVal: "101%",
			},
			wantOutput: []*field.Error{
				{
					Type:  field.ErrorTypeInvalid,
					Field: "test",
					BadValue: intstr.IntOrString{
						Type:   1,
						StrVal: "101%",
					},
					Detail: "must not be greater than 100%",
				},
			},
		},
		{
			name: "valid input - less than 100",
			input: intstr.IntOrString{
				Type:   1,
				StrVal: "99%",
			},
			wantOutput: nil,
		},
		{
			name: "valid input - equal to 100",
			input: intstr.IntOrString{
				Type:   1,
				StrVal: "100%",
			},
			wantOutput: nil,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			testPath := field.NewPath("test")
			output := IsNotMoreThan100Percent(tc.input, testPath)
			if diff := cmp.Diff(tc.wantOutput, output); diff != "" {
				t.Errorf("unexpected result: (-want, +got) %s", diff)
			}
		})
	}
}

func TestValidateUnknownTargetRollingUpdateBudget(t *testing.T) {
	zeroPair := "must not be 0 when `maxSurge` is 0"
	tests := []struct {
		name               string
		surge, unavailable intstr.IntOrString
		wantField          string
		wantDetail         string
	}{
		{name: "percentage that rounds to zero at a small count", surge: intstr.FromInt32(0), unavailable: intstr.FromString("25%")},
		{name: "smallest percentage", surge: intstr.FromInt32(0), unavailable: intstr.FromString("1%")},
		{name: "integer", surge: intstr.FromInt32(0), unavailable: intstr.FromInt32(3)},
		{name: "surge only", surge: intstr.FromInt32(1), unavailable: intstr.FromInt32(0)},
		{name: "zero integers", surge: intstr.FromInt32(0), unavailable: intstr.FromInt32(0), wantField: "maxUnavailable", wantDetail: zeroPair},
		{name: "zero percentages", surge: intstr.FromString("0%"), unavailable: intstr.FromString("0%"), wantField: "maxUnavailable", wantDetail: zeroPair},
		{name: "zero percentage with leading zeros", surge: intstr.FromInt32(0), unavailable: intstr.FromString("00%"), wantField: "maxUnavailable", wantDetail: zeroPair},
		{name: "negative surge", surge: intstr.FromInt32(-1), unavailable: intstr.FromInt32(1), wantField: "maxSurge", wantDetail: "must be greater than or equal to 0"},
		{name: "unavailable above 100%", surge: intstr.FromInt32(0), unavailable: intstr.FromString("101%"), wantField: "maxUnavailable", wantDetail: "must not be greater than 100%"},
		{name: "malformed unavailable", surge: intstr.FromInt32(0), unavailable: intstr.FromString("bad"), wantField: "maxUnavailable", wantDetail: "a valid percent string"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			path := field.NewPath("test")
			errs := ValidateUnknownTargetRollingUpdateBudget(&v1.RollingUpdateConfiguration{MaxSurge: tc.surge, MaxUnavailable: tc.unavailable}, path)
			if tc.wantField == "" {
				if len(errs) != 0 {
					t.Fatalf("unexpected errors: %v", errs)
				}
				return
			}
			if len(errs) != 1 || errs[0].Field != "test."+tc.wantField || !strings.Contains(errs[0].Detail, tc.wantDetail) {
				t.Fatalf("want one error on test.%s containing %q, got %v", tc.wantField, tc.wantDetail, errs)
			}
		})
	}

	if errs := ValidateUnknownTargetRollingUpdateBudget(nil, field.NewPath("test")); len(errs) != 0 {
		t.Fatalf("unexpected errors for a nil configuration: %v", errs)
	}
}

// The autoscaler can scale through /scale below the size where a percentage
// rounds to a nonzero budget; later spec updates must still be admitted.
func TestGeneralValidatePercentageRoundsToZero(t *testing.T) {
	r := &LeaderWorkerSetWebhook{}
	for _, replicas := range []int{1, 4, 5} {
		lws := wrappers.BuildLeaderWorkerSet("default").Replica(replicas).Obj()
		lws.Spec.RolloutStrategy.RollingUpdateConfiguration.MaxUnavailable = intstr.FromString("20%")
		lws.Spec.RolloutStrategy.RollingUpdateConfiguration.MaxSurge = intstr.FromInt32(0)
		if errs := r.generalValidate(lws); len(errs) != 0 {
			t.Fatalf("replicas=%d: unexpected errors: %v", replicas, errs)
		}
	}

	lws := wrappers.BuildLeaderWorkerSet("default").Replica(4).Obj()
	lws.Spec.RolloutStrategy.RollingUpdateConfiguration.MaxUnavailable = intstr.FromString("0%")
	lws.Spec.RolloutStrategy.RollingUpdateConfiguration.MaxSurge = intstr.FromInt32(0)
	if errs := r.generalValidate(lws); len(errs) != 1 || !strings.Contains(errs[0].Detail, "must not be 0 when `maxSurge` is 0") {
		t.Fatalf("want the zero-budget error, got %v", errs)
	}
}

func TestGeneralValidateMaxGroupRestarts(t *testing.T) {
	tests := []struct {
		name      string
		lws       *v1.LeaderWorkerSet
		wantErr   bool
		errSubstr string
	}{
		{
			name: "nil MaxGroupRestarts is always allowed",
			lws: wrappers.BuildLeaderWorkerSet("default").
				RestartPolicy(v1.NoneRestartPolicy).
				Obj(),
			wantErr: false,
		},
		{
			name: "MaxGroupRestarts with RecreateGroupOnPodRestart is allowed",
			lws: wrappers.BuildLeaderWorkerSet("default").
				RestartPolicy(v1.RecreateGroupOnPodRestart).
				MaxGroupRestarts(3).
				Obj(),
			wantErr: false,
		},
		{
			name: "MaxGroupRestarts with None policy is rejected",
			lws: wrappers.BuildLeaderWorkerSet("default").
				RestartPolicy(v1.NoneRestartPolicy).
				MaxGroupRestarts(1).
				Obj(),
			wantErr:   true,
			errSubstr: "maxGroupRestarts is only supported when restartPolicy recreates the group",
		},
		{
			name: "MaxGroupRestarts with RecreateGroupAfterStart is allowed",
			lws: wrappers.BuildLeaderWorkerSet("default").
				RestartPolicy(v1.RecreateGroupAfterStart).
				MaxGroupRestarts(0).
				Obj(),
			wantErr: false,
		},
	}

	r := &LeaderWorkerSetWebhook{}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			errs := r.generalValidate(tc.lws)
			if tc.wantErr {
				if len(errs) == 0 {
					t.Fatalf("expected validation error, got none")
				}
				joined := ""
				for _, e := range errs {
					joined += e.Error() + "\n"
				}
				if !strings.Contains(joined, tc.errSubstr) {
					t.Fatalf("expected error to contain %q, got %q", tc.errSubstr, joined)
				}
			} else if len(errs) != 0 {
				t.Fatalf("unexpected validation error: %v", errs.ToAggregate())
			}
		})
	}
}

func TestGeneralValidateRestartBackoff(t *testing.T) {
	tests := []struct {
		name      string
		lws       *v1.LeaderWorkerSet
		wantErr   bool
		errSubstr string
	}{
		{
			name: "nil RestartBackoff is always allowed",
			lws: wrappers.BuildLeaderWorkerSet("default").
				RestartPolicy(v1.NoneRestartPolicy).
				Obj(),
			wantErr: false,
		},
		{
			name: "RestartBackoff with RecreateGroupOnPodRestart is allowed",
			lws: wrappers.BuildLeaderWorkerSet("default").
				RestartPolicy(v1.RecreateGroupOnPodRestart).
				RestartBackoff(ptr.To(int32(10)), ptr.To(int32(300))).
				Obj(),
			wantErr: false,
		},
		{
			name: "RestartBackoff with RecreateGroupAfterStart is allowed",
			lws: wrappers.BuildLeaderWorkerSet("default").
				RestartPolicy(v1.RecreateGroupAfterStart).
				RestartBackoff(ptr.To(int32(5)), ptr.To(int32(60))).
				Obj(),
			wantErr: false,
		},
		{
			name: "RestartBackoff with None policy is rejected",
			lws: wrappers.BuildLeaderWorkerSet("default").
				RestartPolicy(v1.NoneRestartPolicy).
				RestartBackoff(ptr.To(int32(10)), ptr.To(int32(300))).
				Obj(),
			wantErr:   true,
			errSubstr: "restartBackoff is only supported when restartPolicy recreates the group",
		},
		{
			name: "RestartBackoff with non-positive Base is rejected",
			lws: wrappers.BuildLeaderWorkerSet("default").
				RestartPolicy(v1.RecreateGroupOnPodRestart).
				RestartBackoff(ptr.To(int32(0)), ptr.To(int32(300))).
				Obj(),
			wantErr:   true,
			errSubstr: "must be greater than 0",
		},
		{
			name: "RestartBackoff with non-positive Cap is rejected",
			lws: wrappers.BuildLeaderWorkerSet("default").
				RestartPolicy(v1.RecreateGroupOnPodRestart).
				RestartBackoff(ptr.To(int32(10)), ptr.To(int32(-1))).
				Obj(),
			wantErr:   true,
			errSubstr: "must be greater than 0",
		},
		{
			name: "RestartBackoff with Base > Cap is rejected",
			lws: wrappers.BuildLeaderWorkerSet("default").
				RestartPolicy(v1.RecreateGroupOnPodRestart).
				RestartBackoff(ptr.To(int32(600)), ptr.To(int32(300))).
				Obj(),
			wantErr:   true,
			errSubstr: "baseSeconds must not be greater than capSeconds",
		},
		{
			name: "RestartBackoff with nil Base and Cap < default Base is rejected",
			lws: wrappers.BuildLeaderWorkerSet("default").
				RestartPolicy(v1.RecreateGroupOnPodRestart).
				RestartBackoff(nil, ptr.To(int32(5))).
				Obj(),
			wantErr:   true,
			errSubstr: "baseSeconds must not be greater than capSeconds",
		},
		{
			name: "RestartBackoff with Base > default Cap and nil Cap is rejected",
			lws: wrappers.BuildLeaderWorkerSet("default").
				RestartPolicy(v1.RecreateGroupOnPodRestart).
				RestartBackoff(ptr.To(int32(600)), nil).
				Obj(),
			wantErr:   true,
			errSubstr: "baseSeconds must not be greater than capSeconds",
		},
		{
			name: "RestartBackoff with valid single-field Base is allowed",
			lws: wrappers.BuildLeaderWorkerSet("default").
				RestartPolicy(v1.RecreateGroupOnPodRestart).
				RestartBackoff(ptr.To(int32(20)), nil).
				Obj(),
			wantErr: false,
		},
		{
			name: "RestartBackoff with valid single-field Cap is allowed",
			lws: wrappers.BuildLeaderWorkerSet("default").
				RestartPolicy(v1.RecreateGroupOnPodRestart).
				RestartBackoff(nil, ptr.To(int32(60))).
				Obj(),
			wantErr: false,
		},
	}

	r := &LeaderWorkerSetWebhook{}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			errs := r.generalValidate(tc.lws)
			if tc.wantErr {
				if len(errs) == 0 {
					t.Fatalf("expected validation error, got none")
				}
				joined := ""
				for _, e := range errs {
					joined += e.Error() + "\n"
				}
				if !strings.Contains(joined, tc.errSubstr) {
					t.Fatalf("expected error to contain %q, got %q", tc.errSubstr, joined)
				}
			} else if len(errs) != 0 {
				t.Fatalf("unexpected validation error: %v", errs.ToAggregate())
			}
		})
	}
}

func TestRestartBackoffDefaulting(t *testing.T) {
	r := &LeaderWorkerSetWebhook{}
	lws := wrappers.BuildLeaderWorkerSet("default").
		RestartPolicy(v1.RecreateGroupOnPodRestart).
		Obj()
	lws.Spec.LeaderWorkerTemplate.RestartBackoff = &v1.RestartBackoff{}

	if err := r.Default(context.Background(), lws); err != nil {
		t.Fatalf("unexpected defaulting error: %v", err)
	}

	backoff := lws.Spec.LeaderWorkerTemplate.RestartBackoff
	if backoff.BaseSeconds == nil || *backoff.BaseSeconds != v1.DefaultRestartBackoffBaseSeconds {
		t.Errorf("expected default BaseSeconds %d, got %v", v1.DefaultRestartBackoffBaseSeconds, backoff.BaseSeconds)
	}
	if backoff.CapSeconds == nil || *backoff.CapSeconds != v1.DefaultRestartBackoffCapSeconds {
		t.Errorf("expected default CapSeconds %d, got %v", v1.DefaultRestartBackoffCapSeconds, backoff.CapSeconds)
	}
}

func TestLeaderWorkerSetValidation(t *testing.T) {
	webhook := &LeaderWorkerSetWebhook{}
	ctx := context.Background()

	t.Run("nil replicas should be defaulted", func(t *testing.T) {
		lws := &v1.LeaderWorkerSet{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-lws",
				Namespace: "default",
			},
			Spec: v1.LeaderWorkerSetSpec{
				Replicas: nil, // nil replicas
				LeaderWorkerTemplate: v1.LeaderWorkerTemplate{
					Size: ptr.To[int32](2),
				},
				RolloutStrategy: v1.RolloutStrategy{
					Type: v1.RollingUpdateStrategyType,
					RollingUpdateConfiguration: &v1.RollingUpdateConfiguration{
						MaxUnavailable: intstr.FromInt32(1),
						MaxSurge:       intstr.FromInt32(0),
						Partition:      ptr.To[int32](0),
					},
				},
			},
		}
		if err := webhook.Default(ctx, lws); err != nil {
			t.Fatalf("defaulting LeaderWorkerSet: %v", err)
		}
		if diff := cmp.Diff(ptr.To[int32](1), lws.Spec.Replicas); diff != "" {
			t.Errorf("unexpected replicas (-want +got):\n%s", diff)
		}
		if _, err := webhook.ValidateCreate(ctx, lws); err != nil {
			t.Errorf("validating defaulted LeaderWorkerSet: %v", err)
		}
	})

	t.Run("nil rolling update configuration should not panic", func(t *testing.T) {
		lws := &v1.LeaderWorkerSet{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-lws",
				Namespace: "default",
			},
			Spec: v1.LeaderWorkerSetSpec{
				Replicas: ptr.To[int32](2),
				LeaderWorkerTemplate: v1.LeaderWorkerTemplate{
					Size: ptr.To[int32](2),
				},
				RolloutStrategy: v1.RolloutStrategy{
					Type:                       v1.RollingUpdateStrategyType,
					RollingUpdateConfiguration: nil, // nil configuration
				},
			},
		}
		if err := webhook.Default(ctx, lws); err != nil {
			t.Fatalf("defaulting LeaderWorkerSet: %v", err)
		}
		if lws.Spec.RolloutStrategy.RollingUpdateConfiguration == nil {
			t.Fatal("expected rollingUpdateConfiguration to be defaulted")
		}
		if _, err := webhook.ValidateCreate(ctx, lws); err != nil {
			t.Errorf("validating defaulted LeaderWorkerSet: %v", err)
		}
	})

	t.Run("nil partition in rolling update configuration defaults to 0", func(t *testing.T) {
		lws := &v1.LeaderWorkerSet{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-lws",
				Namespace: "default",
			},
			Spec: v1.LeaderWorkerSetSpec{
				Replicas: ptr.To[int32](2),
				LeaderWorkerTemplate: v1.LeaderWorkerTemplate{
					Size: ptr.To[int32](2),
				},
				RolloutStrategy: v1.RolloutStrategy{
					Type: v1.RollingUpdateStrategyType,
					RollingUpdateConfiguration: &v1.RollingUpdateConfiguration{
						MaxUnavailable: intstr.FromInt32(1),
						MaxSurge:       intstr.FromInt32(0),
					},
				},
			},
		}
		if err := webhook.Default(ctx, lws); err != nil {
			t.Fatalf("defaulting LeaderWorkerSet: %v", err)
		}
		if lws.Spec.RolloutStrategy.RollingUpdateConfiguration.Partition == nil || *lws.Spec.RolloutStrategy.RollingUpdateConfiguration.Partition != 0 {
			t.Fatalf("expected partition to default to 0, got %v", lws.Spec.RolloutStrategy.RollingUpdateConfiguration.Partition)
		}
		if _, err := webhook.ValidateCreate(ctx, lws); err != nil {
			t.Errorf("validating defaulted LeaderWorkerSet: %v", err)
		}
	})

	t.Run("missing subgroup size should return a validation error", func(t *testing.T) {
		lws := &v1.LeaderWorkerSet{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-lws",
				Namespace: "default",
			},
			Spec: v1.LeaderWorkerSetSpec{
				Replicas: ptr.To[int32](1),
				LeaderWorkerTemplate: v1.LeaderWorkerTemplate{
					Size:           ptr.To[int32](2),
					SubGroupPolicy: &v1.SubGroupPolicy{},
				},
			},
		}

		allErrs := webhook.generalValidate(lws)
		if len(allErrs) != 1 {
			t.Fatalf("expected one validation error for missing subGroupSize, got %v", allErrs)
		}
		if allErrs[0].Type != field.ErrorTypeRequired {
			t.Errorf("expected required error, got %q", allErrs[0].Type)
		}
	})

	t.Run("zero subgroup size should return a validation error", func(t *testing.T) {
		lws := &v1.LeaderWorkerSet{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-lws",
				Namespace: "default",
			},
			Spec: v1.LeaderWorkerSetSpec{
				Replicas: ptr.To[int32](1),
				LeaderWorkerTemplate: v1.LeaderWorkerTemplate{
					Size: ptr.To[int32](2),
					SubGroupPolicy: &v1.SubGroupPolicy{
						SubGroupSize: ptr.To[int32](0),
					},
				},
			},
		}

		allErrs := webhook.generalValidate(lws)
		if len(allErrs) != 1 {
			t.Fatalf("expected one validation error for zero subGroupSize, got %v", allErrs)
		}
		if allErrs[0].Type != field.ErrorTypeInvalid {
			t.Errorf("expected invalid error, got %q", allErrs[0].Type)
		}
	})

	t.Run("nil subgroup size on update should not panic", func(t *testing.T) {
		oldLWS := &v1.LeaderWorkerSet{
			ObjectMeta: metav1.ObjectMeta{Name: "test-lws", Namespace: "default"},
			Spec: v1.LeaderWorkerSetSpec{
				Replicas: ptr.To[int32](1),
				LeaderWorkerTemplate: v1.LeaderWorkerTemplate{
					Size: ptr.To[int32](2),
					SubGroupPolicy: &v1.SubGroupPolicy{
						SubGroupSize: nil,
					},
				},
			},
		}
		newLWS := oldLWS.DeepCopy()
		newLWS.Spec.LeaderWorkerTemplate.SubGroupPolicy.SubGroupSize = ptr.To[int32](1)

		if _, err := webhook.ValidateUpdate(ctx, oldLWS, newLWS); err != nil {
			t.Errorf("expected update from a legacy nil subGroupSize to succeed, got: %v", err)
		}
	})

	t.Run("nil new subgroup size on update should return a validation error", func(t *testing.T) {
		oldLWS := &v1.LeaderWorkerSet{
			ObjectMeta: metav1.ObjectMeta{Name: "test-lws", Namespace: "default"},
			Spec: v1.LeaderWorkerSetSpec{
				Replicas: ptr.To[int32](1),
				LeaderWorkerTemplate: v1.LeaderWorkerTemplate{
					Size: ptr.To[int32](2),
					SubGroupPolicy: &v1.SubGroupPolicy{
						SubGroupSize: ptr.To[int32](1),
					},
				},
			},
		}
		newLWS := oldLWS.DeepCopy()
		newLWS.Spec.LeaderWorkerTemplate.SubGroupPolicy.SubGroupSize = nil

		if _, err := webhook.ValidateUpdate(ctx, oldLWS, newLWS); err == nil {
			t.Fatal("expected validation error for a nil subGroupSize")
		}
	})

	t.Run("tpu subgroup partitions should stay aligned", func(t *testing.T) {
		// Regression cases for the TPU env vs subgroup label divergence
		// described in https://github.com/kubernetes-sigs/lws/issues/1284.
		leaderWorker := v1.SubGroupPolicyTypeLeaderWorker
		leaderExcluded := v1.SubGroupPolicyTypeLeaderExcluded
		subGroupSizeField := "spec.leaderWorkerTemplate.subGroupPolicy.subGroupSize"
		subGroupPolicyTypeField := "spec.leaderWorkerTemplate.subGroupPolicy.subGroupPolicyType"
		divergeDetail := "the TPU env and subgroup label partitions diverge"
		leaderExcludedDetail := "LeaderExcluded cannot be used when the leader requests google.com/tpu"
		bothTPUDetail := "size must be divisible by subGroupSize when both leader and workers request google.com/tpu"

		podTemplate := func(name string, withTPU bool) corev1.PodTemplateSpec {
			var limits corev1.ResourceList
			if withTPU {
				limits = corev1.ResourceList{accelerator.TpuResourceName: resource.MustParse("2")}
			}
			return corev1.PodTemplateSpec{
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{{
						Name:      name,
						Image:     "busybox",
						Resources: corev1.ResourceRequirements{Limits: limits},
					}},
				},
			}
		}
		build := func(replicas, size, subGroupSize int32, policyType *v1.SubGroupPolicyType, leaderTPU, workerTPU, implicitLeader bool) *v1.LeaderWorkerSet {
			worker := podTemplate("worker", workerTPU)
			var leader *corev1.PodTemplateSpec
			if !implicitLeader {
				leaderTemplate := podTemplate("leader", leaderTPU)
				leader = &leaderTemplate
			}
			return &v1.LeaderWorkerSet{
				ObjectMeta: metav1.ObjectMeta{Name: "test-lws", Namespace: "default"},
				Spec: v1.LeaderWorkerSetSpec{
					Replicas: ptr.To(replicas),
					LeaderWorkerTemplate: v1.LeaderWorkerTemplate{
						Size:           ptr.To(size),
						SubGroupPolicy: &v1.SubGroupPolicy{SubGroupSize: ptr.To(subGroupSize), Type: policyType},
						LeaderTemplate: leader,
						WorkerTemplate: worker,
					},
				},
			}
		}

		tests := []struct {
			name           string
			replicas       int32
			size           int32
			subGroupSize   int32
			policyType     *v1.SubGroupPolicyType
			leaderTPU      bool
			workerTPU      bool
			implicitLeader bool
			wantField      string
			wantDetail     string
		}{
			{
				name:         "cpu leader and tpu workers with size divisible by subGroupSize",
				replicas:     1,
				size:         4,
				subGroupSize: 2,
				leaderTPU:    false,
				workerTPU:    true,
				wantField:    subGroupSizeField,
				wantDetail:   divergeDetail,
			},
			{
				name:         "explicit LeaderWorker matches the defaulted nil type",
				replicas:     1,
				size:         4,
				subGroupSize: 2,
				policyType:   &leaderWorker,
				leaderTPU:    false,
				workerTPU:    true,
				wantField:    subGroupSizeField,
				wantDetail:   divergeDetail,
			},
			{
				name:         "tpu leader and tpu workers with size divisible by subGroupSize",
				replicas:     1,
				size:         4,
				subGroupSize: 2,
				leaderTPU:    true,
				workerTPU:    true,
			},
			{
				name:         "cpu leader and tpu workers with leader-extra size",
				replicas:     1,
				size:         5,
				subGroupSize: 2,
				leaderTPU:    false,
				workerTPU:    true,
			},
			{
				name:         "pods without tpus accept a leader-in-group partition",
				replicas:     1,
				size:         4,
				subGroupSize: 2,
				leaderTPU:    false,
				workerTPU:    false,
			},
			{
				name:         "LeaderExcluded with a cpu leader and tpu workers",
				replicas:     1,
				size:         5,
				subGroupSize: 2,
				policyType:   &leaderExcluded,
				leaderTPU:    false,
				workerTPU:    true,
			},
			{
				name:           "implicit leader template inherits worker tpus when size is divisible",
				replicas:       1,
				size:           4,
				subGroupSize:   2,
				leaderTPU:      false,
				workerTPU:      true,
				implicitLeader: true,
			},
			{
				name:         "subGroupSize 1 stays valid for a cpu leader and tpu workers",
				replicas:     1,
				size:         3,
				subGroupSize: 1,
				leaderTPU:    false,
				workerTPU:    true,
			},
			{
				name:         "subGroupSize 1 stays valid with explicit LeaderWorker",
				replicas:     1,
				size:         3,
				subGroupSize: 1,
				policyType:   &leaderWorker,
				leaderTPU:    false,
				workerTPU:    true,
			},
			{
				name:         "LeaderExcluded rejects a tpu leader",
				replicas:     1,
				size:         5,
				subGroupSize: 2,
				policyType:   &leaderExcluded,
				leaderTPU:    true,
				workerTPU:    true,
				wantField:    subGroupPolicyTypeField,
				wantDetail:   leaderExcludedDetail,
			},
			{
				name:         "LeaderExcluded rejects a tpu leader even when workers request no tpu",
				replicas:     1,
				size:         5,
				subGroupSize: 2,
				policyType:   &leaderExcluded,
				leaderTPU:    true,
				workerTPU:    false,
				wantField:    subGroupPolicyTypeField,
				wantDetail:   leaderExcludedDetail,
			},
			{
				name:           "LeaderExcluded rejects an implicit leader that inherits worker tpus",
				replicas:       1,
				size:           5,
				subGroupSize:   2,
				policyType:     &leaderExcluded,
				leaderTPU:      false,
				workerTPU:      true,
				implicitLeader: true,
				wantField:      subGroupPolicyTypeField,
				wantDetail:     leaderExcludedDetail,
			},
			{
				name:         "tpu leader and tpu workers reject a leader-extra partition",
				replicas:     1,
				size:         5,
				subGroupSize: 2,
				leaderTPU:    true,
				workerTPU:    true,
				wantField:    subGroupSizeField,
				wantDetail:   bothTPUDetail,
			},
			{
				name:         "explicit LeaderWorker rejects a both-tpu leader-extra partition",
				replicas:     1,
				size:         5,
				subGroupSize: 2,
				policyType:   &leaderWorker,
				leaderTPU:    true,
				workerTPU:    true,
				wantField:    subGroupSizeField,
				wantDetail:   bothTPUDetail,
			},
			{
				name:           "implicit leader inheriting worker tpus rejects a leader-extra partition",
				replicas:       1,
				size:           5,
				subGroupSize:   2,
				leaderTPU:      false,
				workerTPU:      true,
				implicitLeader: true,
				wantField:      subGroupSizeField,
				wantDetail:     bothTPUDetail,
			},
			{
				name:         "tpu leader and cpu workers accept a leader-extra partition",
				replicas:     1,
				size:         5,
				subGroupSize: 2,
				leaderTPU:    true,
				workerTPU:    false,
			},
		}
		createErrs := func(t *testing.T, lws *v1.LeaderWorkerSet) field.ErrorList {
			t.Helper()
			_, err := webhook.ValidateCreate(ctx, lws)
			if err == nil {
				return nil
			}
			agg, ok := err.(interface{ Errors() []error })
			if !ok {
				t.Fatalf("expected an aggregate validation error, got %T: %v", err, err)
			}
			var allErrs field.ErrorList
			for _, item := range agg.Errors() {
				fieldErr, ok := item.(*field.Error)
				if !ok {
					t.Fatalf("expected a field error, got %T: %v", item, item)
				}
				allErrs = append(allErrs, fieldErr)
			}
			return allErrs
		}
		for _, tc := range tests {
			t.Run(tc.name, func(t *testing.T) {
				lws := build(tc.replicas, tc.size, tc.subGroupSize, tc.policyType, tc.leaderTPU, tc.workerTPU, tc.implicitLeader)
				allErrs := createErrs(t, lws)
				if tc.wantField == "" {
					if len(allErrs) != 0 {
						t.Fatalf("expected no validation errors, got %v", allErrs)
					}
					return
				}
				if len(allErrs) != 1 {
					t.Fatalf("expected one validation error, got %v", allErrs)
				}
				if allErrs[0].Type != field.ErrorTypeInvalid {
					t.Errorf("expected invalid error, got %q", allErrs[0].Type)
				}
				if allErrs[0].Field != tc.wantField {
					t.Errorf("expected field %q, got %q", tc.wantField, allErrs[0].Field)
				}
				if !strings.Contains(allErrs[0].Detail, tc.wantDetail) {
					t.Errorf("expected detail to contain %q, got %q", tc.wantDetail, allErrs[0].Detail)
				}
			})
		}

		setUserTPUEnv := func(tpl *corev1.PodTemplateSpec) {
			tpl.Spec.Containers[0].Env = []corev1.EnvVar{{
				Name:  accelerator.TpuWorkerHostNames,
				Value: "custom.default",
			}}
		}

		t.Run("worker-supplied tpu env is not injected so a cpu leader stays valid", func(t *testing.T) {
			lws := build(1, 4, 2, nil, false, true, false)
			setUserTPUEnv(&lws.Spec.LeaderWorkerTemplate.WorkerTemplate)
			allErrs := createErrs(t, lws)
			if len(allErrs) != 0 {
				t.Fatalf("expected no validation errors, got %v", allErrs)
			}
		})

		t.Run("worker-supplied tpu env does not hide a leader that still fails admission", func(t *testing.T) {
			lws := build(1, 5, 2, &leaderExcluded, true, true, false)
			setUserTPUEnv(&lws.Spec.LeaderWorkerTemplate.WorkerTemplate)
			allErrs := createErrs(t, lws)
			if len(allErrs) != 1 {
				t.Fatalf("expected one validation error, got %v", allErrs)
			}
			if allErrs[0].Field != subGroupPolicyTypeField {
				t.Errorf("expected field %q, got %q", subGroupPolicyTypeField, allErrs[0].Field)
			}
			if !strings.Contains(allErrs[0].Detail, leaderExcludedDetail) {
				t.Errorf("expected detail to contain %q, got %q", leaderExcludedDetail, allErrs[0].Detail)
			}
		})

		t.Run("leader-supplied tpu env still rejects LeaderExcluded when workers are injected", func(t *testing.T) {
			lws := build(1, 5, 2, &leaderExcluded, true, true, false)
			setUserTPUEnv(lws.Spec.LeaderWorkerTemplate.LeaderTemplate)
			allErrs := createErrs(t, lws)
			if len(allErrs) != 1 {
				t.Fatalf("expected one validation error, got %v", allErrs)
			}
			if allErrs[0].Field != subGroupPolicyTypeField {
				t.Errorf("expected field %q, got %q", subGroupPolicyTypeField, allErrs[0].Field)
			}
			if !strings.Contains(allErrs[0].Detail, leaderExcludedDetail) {
				t.Errorf("expected detail to contain %q, got %q", leaderExcludedDetail, allErrs[0].Detail)
			}
		})

		t.Run("leader-supplied tpu env allows LeaderExcluded when workers request no tpu", func(t *testing.T) {
			lws := build(1, 5, 2, &leaderExcluded, true, false, false)
			setUserTPUEnv(lws.Spec.LeaderWorkerTemplate.LeaderTemplate)
			allErrs := createErrs(t, lws)
			if len(allErrs) != 0 {
				t.Fatalf("expected no validation errors, got %v", allErrs)
			}
		})

		t.Run("both pods supplying tpu env skip LeaderExcluded injection", func(t *testing.T) {
			lws := build(1, 5, 2, &leaderExcluded, true, true, false)
			setUserTPUEnv(lws.Spec.LeaderWorkerTemplate.LeaderTemplate)
			setUserTPUEnv(&lws.Spec.LeaderWorkerTemplate.WorkerTemplate)
			allErrs := createErrs(t, lws)
			if len(allErrs) != 0 {
				t.Fatalf("expected no validation errors, got %v", allErrs)
			}
		})

		t.Run("worker-supplied tpu env does not hide a leader that is still injected", func(t *testing.T) {
			lws := build(1, 5, 2, nil, true, true, false)
			setUserTPUEnv(&lws.Spec.LeaderWorkerTemplate.WorkerTemplate)
			allErrs := createErrs(t, lws)
			if len(allErrs) != 1 {
				t.Fatalf("expected one validation error, got %v", allErrs)
			}
			if allErrs[0].Field != subGroupSizeField {
				t.Errorf("expected field %q, got %q", subGroupSizeField, allErrs[0].Field)
			}
			if !strings.Contains(allErrs[0].Detail, bothTPUDetail) {
				t.Errorf("expected detail to contain %q, got %q", bothTPUDetail, allErrs[0].Detail)
			}
		})

		t.Run("size 0 does not add a tpu subgroup error on top of the size errors", func(t *testing.T) {
			lws := build(1, 0, 2, nil, false, true, false)
			allErrs := createErrs(t, lws)
			if len(allErrs) == 0 {
				t.Fatal("expected size validation errors")
			}
			for _, err := range allErrs {
				if strings.Contains(err.Detail, "google.com/tpu") {
					t.Errorf("size 0 should not report a TPU subgroup error, got %v", err)
				}
			}
		})

		updateTests := []struct {
			name       string
			old        *v1.LeaderWorkerSet
			new        *v1.LeaderWorkerSet
			wantDetail string
		}{
			{
				name: "annotation update keeps a legacy divergent partition",
				old:  build(1, 4, 2, nil, false, true, false),
				new: func() *v1.LeaderWorkerSet {
					updated := build(1, 4, 2, nil, false, true, false)
					updated.Annotations = map[string]string{"example.com/touch": "1"}
					return updated
				}(),
			},
			{
				name: "defaulting nil type to LeaderWorker keeps a legacy divergent partition",
				old:  build(1, 4, 2, nil, false, true, false),
				new: func() *v1.LeaderWorkerSet {
					updated := build(1, 4, 2, &leaderWorker, false, true, false)
					updated.Annotations = map[string]string{"example.com/touch": "1"}
					return updated
				}(),
			},
			{
				name: "worker image change keeps a legacy divergent partition",
				old:  build(2, 4, 2, nil, false, true, false),
				new: func() *v1.LeaderWorkerSet {
					updated := build(2, 4, 2, nil, false, true, false)
					updated.Spec.LeaderWorkerTemplate.WorkerTemplate.Spec.Containers[0].Image = "other-image"
					return updated
				}(),
			},
			{
				name: "scaling replicas down keeps a legacy divergent partition",
				old:  build(2, 4, 2, nil, false, true, false),
				new:  build(1, 4, 2, nil, false, true, false),
			},
			{
				name: "scaling replicas up keeps a legacy divergent partition",
				old:  build(1, 4, 2, nil, false, true, false),
				new:  build(2, 4, 2, nil, false, true, false),
			},
			{
				name: "resizing a legacy divergent partition stays allowed",
				old:  build(1, 4, 2, nil, false, true, false),
				new:  build(1, 6, 2, nil, false, true, false),
			},
			{
				name: "resizing to a leader-extra size makes the partition valid",
				old:  build(1, 4, 2, nil, false, true, false),
				new:  build(1, 5, 2, nil, false, true, false),
			},
			{
				name: "adding tpus to the leader makes a divisible partition valid",
				old:  build(1, 4, 2, nil, false, true, false),
				new:  build(1, 4, 2, nil, true, true, false),
			},
			{
				name:       "a valid object cannot be updated into a divergent partition",
				old:        build(1, 5, 2, nil, false, true, false),
				new:        build(1, 4, 2, nil, false, true, false),
				wantDetail: divergeDetail,
			},
			{
				name: "a legacy both-tpu leader-extra group can switch to LeaderExcluded",
				old:  build(1, 5, 2, &leaderWorker, true, true, false),
				new:  build(1, 5, 2, &leaderExcluded, true, true, false),
			},
			{
				name: "a legacy LeaderExcluded tpu leader can switch to LeaderWorker",
				old:  build(1, 5, 2, &leaderExcluded, true, true, false),
				new:  build(1, 5, 2, &leaderWorker, true, true, false),
			},
			{
				name:       "a valid both-tpu group cannot switch to LeaderExcluded",
				old:        build(1, 4, 2, &leaderWorker, true, true, false),
				new:        build(1, 5, 2, &leaderExcluded, true, true, false),
				wantDetail: leaderExcludedDetail,
			},
			{
				name: "adding worker tpu env makes a divergent partition valid",
				old:  build(1, 4, 2, nil, false, true, false),
				new: func() *v1.LeaderWorkerSet {
					updated := build(1, 4, 2, nil, false, true, false)
					setUserTPUEnv(&updated.Spec.LeaderWorkerTemplate.WorkerTemplate)
					return updated
				}(),
			},
			{
				name: "leader tpu env on a legacy LeaderExcluded group stays allowed",
				old:  build(1, 5, 2, &leaderExcluded, true, true, false),
				new: func() *v1.LeaderWorkerSet {
					updated := build(1, 5, 2, &leaderExcluded, true, true, false)
					setUserTPUEnv(updated.Spec.LeaderWorkerTemplate.LeaderTemplate)
					return updated
				}(),
			},
			{
				name: "removing leader tpu env on a legacy both-tpu group stays allowed",
				old: func() *v1.LeaderWorkerSet {
					existing := build(1, 5, 2, nil, true, true, false)
					setUserTPUEnv(existing.Spec.LeaderWorkerTemplate.LeaderTemplate)
					return existing
				}(),
				new: build(1, 5, 2, nil, true, true, false),
			},
		}
		for _, tc := range updateTests {
			t.Run(tc.name, func(t *testing.T) {
				_, err := webhook.ValidateUpdate(ctx, tc.old, tc.new)
				if tc.wantDetail == "" {
					if err != nil {
						t.Fatalf("expected update to succeed, got %v", err)
					}
					return
				}
				if err == nil {
					t.Fatal("expected validation error")
				}
				if !strings.Contains(err.Error(), tc.wantDetail) {
					t.Fatalf("expected error to contain %q, got %v", tc.wantDetail, err)
				}
			})
		}
	})

	t.Run("nil old network config on update should not panic", func(t *testing.T) {
		oldLWS := &v1.LeaderWorkerSet{
			ObjectMeta: metav1.ObjectMeta{Name: "test-lws", Namespace: "default"},
			Spec: v1.LeaderWorkerSetSpec{
				Replicas: ptr.To[int32](1),
				LeaderWorkerTemplate: v1.LeaderWorkerTemplate{
					Size: ptr.To[int32](1),
				},
				NetworkConfig: nil,
			},
		}
		newLWS := oldLWS.DeepCopy()
		newLWS.Spec.NetworkConfig = &v1.NetworkConfig{}

		if _, err := webhook.ValidateUpdate(ctx, oldLWS, newLWS); err == nil {
			t.Fatal("expected validation error for a nil subdomainPolicy")
		}
	})

	t.Run("immutable scheduling fields on update should return a validation error", func(t *testing.T) {
		schedWebhook := &LeaderWorkerSetWebhook{SchedulerProvider: schedulerprovider.Kubernetes}
		oldLWS := &v1.LeaderWorkerSet{
			ObjectMeta: metav1.ObjectMeta{Name: "test-lws", Namespace: "default"},
			Spec: v1.LeaderWorkerSetSpec{
				Replicas:      ptr.To[int32](2),
				StartupPolicy: v1.LeaderCreatedStartupPolicy,
				Scheduling:    &v1.LeaderWorkerSetScheduling{},
				LeaderWorkerTemplate: v1.LeaderWorkerTemplate{
					Size: ptr.To[int32](2),
				},
			},
		}
		newLWS := oldLWS.DeepCopy()
		newLWS.Spec.Scheduling.Replica = &v1.LeaderWorkerSetReplicaScheduling{
			SchedulingPolicy: &schedulingv1alpha3.WorkloadCompositePodGroupSchedulingPolicy{
				Basic: &schedulingv1alpha3.WorkloadCompositePodGroupBasicSchedulingPolicy{},
			},
		}

		if _, err := schedWebhook.ValidateUpdate(ctx, oldLWS, newLWS); err == nil {
			t.Fatal("expected validation error when changing schedulingPolicy on update")
		}
	})
}

func TestPodTerminationPolicyDefaultAndValidation(t *testing.T) {
	ctx := context.TODO()
	webhook := &LeaderWorkerSetWebhook{}

	t.Run("defaulting sets Sequential policy", func(t *testing.T) {
		lws := wrappers.BuildLeaderWorkerSet("test-lws").Obj()
		lws.Spec.PodTerminationPolicy = ""
		if err := webhook.Default(ctx, lws); err != nil {
			t.Fatalf("unexpected error during defaulting: %v", err)
		}
		if lws.Spec.PodTerminationPolicy != v1.SequentialPodTerminationPolicy {
			t.Errorf("expected podTerminationPolicy to default to %q, got %q", v1.SequentialPodTerminationPolicy, lws.Spec.PodTerminationPolicy)
		}
	})

	t.Run("validate create accepts valid policies", func(t *testing.T) {
		for _, policy := range []v1.PodTerminationPolicyType{v1.SequentialPodTerminationPolicy, v1.ParallelPodTerminationPolicy} {
			lws := wrappers.BuildLeaderWorkerSet("test-lws").Obj()
			lws.Spec.PodTerminationPolicy = policy
			if _, err := webhook.ValidateCreate(ctx, lws); err != nil {
				t.Errorf("expected policy %q to be accepted, got error: %v", policy, err)
			}
		}
	})

	t.Run("validate create rejects invalid policy", func(t *testing.T) {
		lws := wrappers.BuildLeaderWorkerSet("test-lws").Obj()
		lws.Spec.PodTerminationPolicy = "InvalidPolicy"
		if _, err := webhook.ValidateCreate(ctx, lws); err == nil {
			t.Errorf("expected invalid policy to be rejected")
		}
	})

	t.Run("validate update rejects mutating policy", func(t *testing.T) {
		oldLWS := wrappers.BuildLeaderWorkerSet("test-lws").Obj()
		oldLWS.Spec.PodTerminationPolicy = v1.SequentialPodTerminationPolicy

		newLWS := oldLWS.DeepCopy()
		newLWS.Spec.PodTerminationPolicy = v1.ParallelPodTerminationPolicy

		if _, err := webhook.ValidateUpdate(ctx, oldLWS, newLWS); err == nil {
			t.Errorf("expected policy update from Sequential to Parallel to be rejected as immutable")
		}

		// Reverting back to Sequential should also be rejected
		parallelLWS := oldLWS.DeepCopy()
		parallelLWS.Spec.PodTerminationPolicy = v1.ParallelPodTerminationPolicy
		sequentialLWS := oldLWS.DeepCopy()
		sequentialLWS.Spec.PodTerminationPolicy = v1.SequentialPodTerminationPolicy
		if _, err := webhook.ValidateUpdate(ctx, parallelLWS, sequentialLWS); err == nil {
			t.Errorf("expected policy update from Parallel to Sequential to be rejected as immutable")
		}

		// Same policy should succeed
		sameLWS := oldLWS.DeepCopy()
		sameLWS.Spec.PodTerminationPolicy = v1.SequentialPodTerminationPolicy
		if _, err := webhook.ValidateUpdate(ctx, oldLWS, sameLWS); err != nil {
			t.Errorf("expected same policy update to be accepted, got: %v", err)
		}

		// Updating when unset/empty on old and Sequential on new should succeed (both normalize to Sequential)
		emptyLWS := oldLWS.DeepCopy()
		emptyLWS.Spec.PodTerminationPolicy = ""
		if _, err := webhook.ValidateUpdate(ctx, emptyLWS, sequentialLWS); err != nil {
			t.Errorf("expected empty to Sequential update to be accepted, got: %v", err)
		}
	})
}

func TestValidatePlacementPolicy(t *testing.T) {
	exclusive := func(topology string) *v1.SubGroupPlacementPolicy {
		return &v1.SubGroupPlacementPolicy{Type: v1.PlacementExclusiveTopology, Topology: topology}
	}
	tests := []struct {
		name           string
		annotations    map[string]string
		groupPolicy    *v1.SubGroupPlacementPolicy
		subGroupPolicy *v1.SubGroupPlacementPolicy
		errSubstr      string
	}{
		{
			name:           "group and subgroup on different topologies",
			groupPolicy:    exclusive("topology.kubernetes.io/zone"),
			subGroupPolicy: exclusive("cloud.google.com/gke-nodepool"),
		},
		{
			name:        "invalid group topology",
			groupPolicy: exclusive("not a label key"),
			errSubstr:   "spec.placementPolicy.topology",
		},
		{
			name:           "invalid subgroup topology",
			subGroupPolicy: exclusive("-rack"),
			errSubstr:      "spec.placementPolicy.subGroup.topology",
		},
		{
			name:           "group and subgroup on the same topology",
			groupPolicy:    exclusive("rack"),
			subGroupPolicy: exclusive("rack"),
			errSubstr:      "spec.placementPolicy.subGroup.topology: Invalid value: \"rack\": group and subgroup exclusive placement must use different topology keys",
		},
		{
			name:           "subgroup field on the group annotation's topology",
			annotations:    map[string]string{v1.ExclusiveKeyAnnotationKey: "rack"},
			subGroupPolicy: exclusive("rack"),
			errSubstr:      "spec.placementPolicy.subGroup.topology: Invalid value: \"rack\": group and subgroup exclusive placement must use different topology keys",
		},
		{
			name:        "group field on the subgroup annotation's topology",
			annotations: map[string]string{v1.SubGroupExclusiveKeyAnnotationKey: "rack"},
			groupPolicy: exclusive("rack"),
			errSubstr:   "spec.placementPolicy.topology: Invalid value: \"rack\": group and subgroup exclusive placement must use different topology keys",
		},
		{
			name:           "subgroup field and group annotation on different topologies",
			annotations:    map[string]string{v1.ExclusiveKeyAnnotationKey: "topology.kubernetes.io/zone"},
			subGroupPolicy: exclusive("rack"),
		},
		{
			name: "group Own scope is accepted without annotations",
			groupPolicy: &v1.SubGroupPlacementPolicy{
				Type:     v1.PlacementExclusiveTopology,
				Scope:    v1.PlacementScopeOwn,
				Topology: "topology.kubernetes.io/zone",
			},
		},
		{
			name: "group and subgroup Own scope on different topologies",
			groupPolicy: &v1.SubGroupPlacementPolicy{
				Type:     v1.PlacementExclusiveTopology,
				Scope:    v1.PlacementScopeOwn,
				Topology: "topology.kubernetes.io/zone",
			},
			subGroupPolicy: &v1.SubGroupPlacementPolicy{
				Type:     v1.PlacementExclusiveTopology,
				Scope:    v1.PlacementScopeOwn,
				Topology: "cloud.google.com/gke-nodepool",
			},
		},
		{
			name:        "group Own scope on the subgroup annotation's topology",
			annotations: map[string]string{v1.SubGroupExclusiveKeyAnnotationKey: "rack"},
			groupPolicy: &v1.SubGroupPlacementPolicy{
				Type:     v1.PlacementExclusiveTopology,
				Scope:    v1.PlacementScopeOwn,
				Topology: "rack",
			},
			errSubstr: "spec.placementPolicy.topology: Invalid value: \"rack\": group and subgroup exclusive placement must use different topology keys",
		},
	}

	r := &LeaderWorkerSetWebhook{}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			lws := wrappers.BuildLeaderWorkerSet("default").Size(4).SubGroupSize(2).Annotation(tc.annotations).Obj()
			lws.Spec.PlacementPolicy = testPlacementPolicy(tc.groupPolicy, tc.subGroupPolicy)
			err := r.generalValidate(lws).ToAggregate()
			if tc.errSubstr == "" {
				if err != nil {
					t.Fatalf("unexpected validation error: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.errSubstr) {
				t.Fatalf("expected error containing %q, got %v", tc.errSubstr, err)
			}
		})
	}
}

// placementPolicy is part of the revision, so it can be added, changed and
// removed on a live LeaderWorkerSet.
func TestValidateUpdatePlacementPolicyMutable(t *testing.T) {
	zone := &v1.SubGroupPlacementPolicy{Type: v1.PlacementExclusiveTopology, Topology: "topology.kubernetes.io/zone"}
	rack := &v1.SubGroupPlacementPolicy{Type: v1.PlacementExclusiveTopology, Topology: "rack"}
	tests := []struct {
		name                     string
		oldGroup, newGroup       *v1.SubGroupPlacementPolicy
		oldSubGroup, newSubGroup *v1.SubGroupPlacementPolicy
	}{
		{name: "unchanged", oldGroup: zone, newGroup: zone, oldSubGroup: rack, newSubGroup: rack},
		{name: "group policy added", newGroup: zone},
		{name: "group policy changed", oldGroup: zone, newGroup: rack},
		{name: "group policy removed", oldGroup: zone},
		{name: "subgroup policy changed", oldSubGroup: rack, newSubGroup: zone},
	}

	r := &LeaderWorkerSetWebhook{}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			oldLws := wrappers.BuildLeaderWorkerSet("default").Size(4).SubGroupSize(2).Obj()
			oldLws.Spec.PlacementPolicy = testPlacementPolicy(tc.oldGroup, tc.oldSubGroup)
			newLws := oldLws.DeepCopy()
			newLws.Spec.PlacementPolicy = testPlacementPolicy(tc.newGroup, tc.newSubGroup)
			if _, err := r.ValidateUpdate(context.Background(), oldLws, newLws); err != nil {
				t.Fatalf("unexpected validation error: %v", err)
			}
		})
	}
}

func TestValidateUpdateVolumeClaimTemplates(t *testing.T) {
	templates := func(lws *v1.LeaderWorkerSet) []corev1.PersistentVolumeClaim {
		return lws.Spec.LeaderWorkerTemplate.VolumeClaimTemplates
	}
	tests := []struct {
		name string
		// old returns the templates of the old object. The default is one
		// "weights" template requesting 1Gi.
		old     func() []corev1.PersistentVolumeClaim
		mutate  func(lws *v1.LeaderWorkerSet)
		wantErr bool
	}{
		{name: "unchanged", mutate: func(*v1.LeaderWorkerSet) {}},
		{
			name:   "same quantity written differently",
			mutate: func(lws *v1.LeaderWorkerSet) { templates(lws)[0] = testClaim("weights", "1024Mi") },
		},
		{
			// Labels are not copied to the StatefulSets.
			name:   "label added",
			mutate: func(lws *v1.LeaderWorkerSet) { templates(lws)[0].Labels = map[string]string{"a": "b"} },
		},
		{name: "replicas changed", mutate: func(lws *v1.LeaderWorkerSet) { lws.Spec.Replicas = ptr.To[int32](3) }},
		{
			// The StatefulSet accepts an empty map in place of an omitted one.
			name:   "empty limits added",
			mutate: func(lws *v1.LeaderWorkerSet) { templates(lws)[0].Spec.Resources.Limits = corev1.ResourceList{} },
		},
		{
			// The API server defaults volumeMode to Filesystem.
			name: "default volumeMode written explicitly",
			mutate: func(lws *v1.LeaderWorkerSet) {
				templates(lws)[0].Spec.VolumeMode = ptr.To(corev1.PersistentVolumeFilesystem)
			},
		},
		{
			name: "default volumeMode removed",
			old: func() []corev1.PersistentVolumeClaim {
				c := testClaim("weights", "1Gi")
				c.Spec.VolumeMode = ptr.To(corev1.PersistentVolumeFilesystem)
				return []corev1.PersistentVolumeClaim{c}
			},
			mutate: func(lws *v1.LeaderWorkerSet) { templates(lws)[0].Spec.VolumeMode = nil },
		},
		{
			name:    "storage request changed",
			mutate:  func(lws *v1.LeaderWorkerSet) { templates(lws)[0] = testClaim("weights", "2Gi") },
			wantErr: true,
		},
		{
			name: "storage limit set",
			mutate: func(lws *v1.LeaderWorkerSet) {
				templates(lws)[0].Spec.Resources.Limits = corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("2Gi")}
			},
			wantErr: true,
		},
		{
			name:    "storage class set",
			mutate:  func(lws *v1.LeaderWorkerSet) { templates(lws)[0].Spec.StorageClassName = ptr.To("fast") },
			wantErr: true,
		},
		{
			name:    "name changed",
			mutate:  func(lws *v1.LeaderWorkerSet) { templates(lws)[0].Name = "cache" },
			wantErr: true,
		},
		{
			name: "access modes changed",
			mutate: func(lws *v1.LeaderWorkerSet) {
				templates(lws)[0].Spec.AccessModes = []corev1.PersistentVolumeAccessMode{corev1.ReadWriteMany}
			},
			wantErr: true,
		},
		{
			name: "volumeMode changed to Block",
			mutate: func(lws *v1.LeaderWorkerSet) {
				templates(lws)[0].Spec.VolumeMode = ptr.To(corev1.PersistentVolumeBlock)
			},
			wantErr: true,
		},
		{
			name: "templates reordered",
			old: func() []corev1.PersistentVolumeClaim {
				return []corev1.PersistentVolumeClaim{testClaim("weights", "1Gi"), testClaim("cache", "1Gi")}
			},
			mutate: func(lws *v1.LeaderWorkerSet) {
				lws.Spec.LeaderWorkerTemplate.VolumeClaimTemplates = []corev1.PersistentVolumeClaim{testClaim("cache", "1Gi"), testClaim("weights", "1Gi")}
			},
			wantErr: true,
		},
		{
			name: "template added",
			mutate: func(lws *v1.LeaderWorkerSet) {
				lws.Spec.LeaderWorkerTemplate.VolumeClaimTemplates = append(templates(lws), testClaim("cache", "1Gi"))
			},
			wantErr: true,
		},
		{
			name: "first template added",
			old:  func() []corev1.PersistentVolumeClaim { return nil },
			mutate: func(lws *v1.LeaderWorkerSet) {
				lws.Spec.LeaderWorkerTemplate.VolumeClaimTemplates = []corev1.PersistentVolumeClaim{testClaim("weights", "1Gi")}
			},
			wantErr: true,
		},
		{
			name:    "template removed",
			mutate:  func(lws *v1.LeaderWorkerSet) { lws.Spec.LeaderWorkerTemplate.VolumeClaimTemplates = nil },
			wantErr: true,
		},
	}

	r := &LeaderWorkerSetWebhook{}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			old := []corev1.PersistentVolumeClaim{testClaim("weights", "1Gi")}
			if tc.old != nil {
				old = tc.old()
			}
			oldLws := wrappers.BuildLeaderWorkerSet("default").VolumeClaimTemplates(old).Obj()
			newLws := oldLws.DeepCopy()
			tc.mutate(newLws)
			_, err := r.ValidateUpdate(context.Background(), oldLws, newLws)
			if tc.wantErr {
				if err == nil || !strings.Contains(err.Error(), "spec.leaderWorkerTemplate.volumeClaimTemplates") {
					t.Fatalf("ValidateUpdate() error = %v, want a volumeClaimTemplates error", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("ValidateUpdate() error = %v, want nil", err)
			}
		})
	}
}

// TestValidateUpdateVolumeClaimTemplatesMatchesLeaderStatefulSet covers an
// object whose templates were changed before the check existed. Its leader
// StatefulSet still has the original templates, so reverting to them is
// admitted.
func TestValidateUpdateVolumeClaimTemplatesMatchesLeaderStatefulSet(t *testing.T) {
	// The LWS drifted to 2Gi while its leader StatefulSet kept 1Gi, with the
	// volumeMode the API server filled in.
	drifted := wrappers.BuildLeaderWorkerSet("default").VolumeClaimTemplates([]corev1.PersistentVolumeClaim{testClaim("weights", "2Gi")}).Obj()
	drifted.UID = "lws-uid"
	live := testClaim("weights", "1Gi")
	live.Spec.VolumeMode = ptr.To(corev1.PersistentVolumeFilesystem)
	leaderSts := func(owner types.UID) *appsv1.StatefulSet {
		return &appsv1.StatefulSet{
			ObjectMeta: metav1.ObjectMeta{
				Name:      drifted.Name,
				Namespace: drifted.Namespace,
				OwnerReferences: []metav1.OwnerReference{{
					APIVersion: v1.GroupVersion.String(), Kind: "LeaderWorkerSet", Name: drifted.Name, UID: owner, Controller: ptr.To(true),
				}},
			},
			Spec: appsv1.StatefulSetSpec{VolumeClaimTemplates: []corev1.PersistentVolumeClaim{live}},
		}
	}
	tests := []struct {
		name    string
		objs    []client.Object
		getErr  error
		storage string
		wantErr string
	}{
		{name: "revert to the live templates", objs: []client.Object{leaderSts("lws-uid")}, storage: "1Gi"},
		{name: "change to other templates", objs: []client.Object{leaderSts("lws-uid")}, storage: "3Gi", wantErr: "Forbidden"},
		{name: "StatefulSet owned by another object", objs: []client.Object{leaderSts("other-uid")}, storage: "1Gi", wantErr: "Forbidden"},
		{name: "no leader StatefulSet", storage: "1Gi", wantErr: "Forbidden"},
		{name: "StatefulSet read fails", getErr: errors.New("boom"), storage: "1Gi", wantErr: "Internal error"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			sch := runtime.NewScheme()
			if err := appsv1.AddToScheme(sch); err != nil {
				t.Fatal(err)
			}
			c := fake.NewClientBuilder().WithScheme(sch).WithObjects(tc.objs...).WithInterceptorFuncs(interceptor.Funcs{
				Get: func(ctx context.Context, cl client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if tc.getErr != nil {
						return tc.getErr
					}
					return cl.Get(ctx, key, obj, opts...)
				},
			}).Build()
			r := &LeaderWorkerSetWebhook{Reader: c}
			newLws := drifted.DeepCopy()
			newLws.Spec.LeaderWorkerTemplate.VolumeClaimTemplates = []corev1.PersistentVolumeClaim{testClaim("weights", tc.storage)}
			_, err := r.ValidateUpdate(context.Background(), drifted, newLws)
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("ValidateUpdate() error = %v, want nil", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("ValidateUpdate() error = %v, want %q", err, tc.wantErr)
			}
		})
	}
}

// testClaim returns a ReadWriteOnce claim template requesting storage.
func testClaim(name, storage string) corev1.PersistentVolumeClaim {
	return corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec: corev1.PersistentVolumeClaimSpec{
			AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
			Resources: corev1.VolumeResourceRequirements{
				Requests: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse(storage)},
			},
		},
	}
}

func TestValidatePlacementPolicyAnnotationConflict(t *testing.T) {
	rack := &v1.SubGroupPlacementPolicy{Type: v1.PlacementExclusiveTopology, Topology: "rack"}
	none := &v1.SubGroupPlacementPolicy{Type: v1.PlacementNone}
	tests := []struct {
		name           string
		annotations    map[string]string
		groupPolicy    *v1.SubGroupPlacementPolicy
		subGroupPolicy *v1.SubGroupPlacementPolicy
		errSubstr      string
		errContains    string
	}{
		{name: "matching group annotation", annotations: map[string]string{v1.ExclusiveKeyAnnotationKey: "rack"}, groupPolicy: rack},
		{name: "matching subgroup annotation", annotations: map[string]string{v1.SubGroupExclusiveKeyAnnotationKey: "rack"}, subGroupPolicy: rack},
		{name: "group Own scope without the annotation", groupPolicy: &v1.SubGroupPlacementPolicy{Type: v1.PlacementExclusiveTopology, Scope: v1.PlacementScopeOwn, Topology: "rack"}},
		{
			name:        "group Own scope with the annotation is rejected",
			annotations: map[string]string{v1.ExclusiveKeyAnnotationKey: "rack"},
			groupPolicy: &v1.SubGroupPlacementPolicy{Type: v1.PlacementExclusiveTopology, Scope: v1.PlacementScopeOwn, Topology: "rack"},
			errSubstr:   "spec.placementPolicy.topology",
			errContains: "requires removing annotation",
		},
		{
			name:           "subgroup Own scope with the annotation is rejected",
			annotations:    map[string]string{v1.SubGroupExclusiveKeyAnnotationKey: "rack"},
			subGroupPolicy: &v1.SubGroupPlacementPolicy{Type: v1.PlacementExclusiveTopology, Scope: v1.PlacementScopeOwn, Topology: "rack"},
			errSubstr:      "spec.placementPolicy.subGroup.topology",
			errContains:    "requires removing annotation",
		},
		{
			name:        "different group annotation",
			annotations: map[string]string{v1.ExclusiveKeyAnnotationKey: "zone"},
			groupPolicy: rack,
			errSubstr:   "spec.placementPolicy.topology",
		},
		{
			name:           "None falls back to the group annotation",
			annotations:    map[string]string{v1.ExclusiveKeyAnnotationKey: "topology.kubernetes.io/zone"},
			groupPolicy:    none,
			subGroupPolicy: rack,
		},
		{
			name:           "different subgroup annotation",
			annotations:    map[string]string{v1.SubGroupExclusiveKeyAnnotationKey: "zone"},
			subGroupPolicy: rack,
			errSubstr:      "spec.placementPolicy.subGroup.topology",
		},
	}

	r := &LeaderWorkerSetWebhook{}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			lws := wrappers.BuildLeaderWorkerSet("default").Size(4).SubGroupSize(2).Obj()
			lws.Annotations = tc.annotations
			lws.Spec.PlacementPolicy = testPlacementPolicy(tc.groupPolicy, tc.subGroupPolicy)
			_, err := r.ValidateCreate(context.Background(), lws)
			if tc.errSubstr == "" {
				if err != nil {
					t.Fatalf("unexpected validation error: %v", err)
				}
				return
			}
			wantDetail := tc.errContains
			if wantDetail == "" {
				wantDetail = "conflicts with annotation"
			}
			if err == nil || !strings.Contains(err.Error(), tc.errSubstr+": Invalid value") || !strings.Contains(err.Error(), wantDetail) {
				t.Fatalf("expected a conflict on %s, got %v", tc.errSubstr, err)
			}
		})
	}
}

func TestValidateTemplateInternalPlacementAnnotations(t *testing.T) {
	r := &LeaderWorkerSetWebhook{}
	annotations := func(keys ...string) map[string]string {
		m := map[string]string{}
		for _, k := range keys {
			m[k] = "Own"
		}
		return m
	}

	t.Run("template annotations are rejected on create", func(t *testing.T) {
		lws := wrappers.BuildLeaderWorkerSet("default").Size(2).Obj()
		lws.Spec.LeaderWorkerTemplate.WorkerTemplate.Annotations = annotations(v1.ExclusiveScopeAnnotationKey)
		_, err := r.ValidateCreate(context.Background(), lws)
		if err == nil || !strings.Contains(err.Error(), "leaderworkerset.sigs.k8s.io/exclusive-scope") || !strings.Contains(err.Error(), "cannot be set") {
			t.Fatalf("expected the worker template exclusive-scope annotation to be rejected, got %v", err)
		}

		lws = wrappers.BuildLeaderWorkerSet("default").Size(2).Obj()
		lws.Spec.LeaderWorkerTemplate.LeaderTemplate = &corev1.PodTemplateSpec{}
		lws.Spec.LeaderWorkerTemplate.LeaderTemplate.Annotations = annotations(v1.ExclusiveEnforcementAnnotationKey, v1.SubGroupExclusiveScopeAnnotationKey)
		_, err = r.ValidateCreate(context.Background(), lws)
		if err == nil || !strings.Contains(err.Error(), "leaderworkerset.sigs.k8s.io/exclusive-enforcement") || !strings.Contains(err.Error(), "leaderworkerset.sigs.k8s.io/subgroup-exclusive-scope") {
			t.Fatalf("expected the leader template placement annotations to be rejected, got %v", err)
		}
	})

	t.Run("the guarantee cannot be relaxed through a template annotation", func(t *testing.T) {
		lws := wrappers.BuildLeaderWorkerSet("default").Size(2).Obj()
		lws.Spec.PlacementPolicy = &v1.PlacementPolicy{Type: v1.PlacementExclusiveTopology, Topology: "rack"}
		lws.Spec.LeaderWorkerTemplate.WorkerTemplate.Annotations = map[string]string{
			v1.ExclusiveScopeAnnotationKey:       "Own",
			v1.ExclusiveEnforcementAnnotationKey: "Preferred",
		}
		_, err := r.ValidateCreate(context.Background(), lws)
		if err == nil || !strings.Contains(err.Error(), "exclusive-scope") {
			t.Fatalf("expected a relaxed scope to be rejected, got %v", err)
		}
	})

	t.Run("a value unchanged from the old template stays updatable", func(t *testing.T) {
		lws := wrappers.BuildLeaderWorkerSet("default").Size(2).Obj()
		lws.Spec.LeaderWorkerTemplate.WorkerTemplate.Annotations = map[string]string{v1.ExclusiveScopeAnnotationKey: "Own"}
		old := lws.DeepCopy()
		if _, err := r.ValidateUpdate(context.Background(), old, lws); err != nil {
			t.Fatalf("expected an unchanged annotation to be accepted, got %v", err)
		}
	})
}

func TestPlacementPolicyWarnings(t *testing.T) {
	policy := &v1.SubGroupPlacementPolicy{Type: v1.PlacementExclusiveTopology, Topology: "rack"}
	const (
		groupDeprecated            = "annotation leaderworkerset.sigs.k8s.io/exclusive-topology=rack is deprecated, use spec.placementPolicy instead"
		groupTemplateDeprecated    = "annotation leaderworkerset.sigs.k8s.io/exclusive-topology=rack on the worker template is deprecated, use spec.placementPolicy instead"
		subGroupDeprecated         = "annotation leaderworkerset.sigs.k8s.io/subgroup-exclusive-topology=rack is deprecated, use spec.placementPolicy.subGroup instead"
		subGroupTemplateDeprecated = "annotation leaderworkerset.sigs.k8s.io/subgroup-exclusive-topology=rack on the worker template is deprecated, use spec.placementPolicy.subGroup instead"
		kueueCombined              = "exclusive placement is combined with kueue.x-k8s.io/podset-required-topology: Kueue topology-aware scheduling does not account for the affinity that exclusive placement injects, so a group can be assigned a domain it cannot schedule in"
	)
	kueue := map[string]string{"kueue.x-k8s.io/podset-required-topology": "rack"}
	tests := []struct {
		name                string
		annotations         map[string]string
		templateAnnotations map[string]string
		groupPolicy         *v1.SubGroupPlacementPolicy
		subGroupPolicy      *v1.SubGroupPlacementPolicy
		want                admission.Warnings
	}{
		{name: "no annotations"},
		{name: "placementPolicy only", groupPolicy: policy, subGroupPolicy: &v1.SubGroupPlacementPolicy{Type: v1.PlacementNone}},
		{
			name:        "exclusive-topology annotation",
			annotations: map[string]string{v1.ExclusiveKeyAnnotationKey: "rack"},
			want:        admission.Warnings{groupDeprecated},
		},
		{
			name:        "exclusive-topology annotation and matching placementPolicy",
			annotations: map[string]string{v1.ExclusiveKeyAnnotationKey: "rack"},
			groupPolicy: policy,
			want:        admission.Warnings{groupDeprecated},
		},
		{
			name:        "subgroup-exclusive-topology annotation",
			annotations: map[string]string{v1.SubGroupExclusiveKeyAnnotationKey: "rack"},
			want:        admission.Warnings{subGroupDeprecated},
		},
		{
			name:                "exclusive-topology annotation on the worker template",
			templateAnnotations: map[string]string{v1.ExclusiveKeyAnnotationKey: "rack"},
			want:                admission.Warnings{groupTemplateDeprecated},
		},
		{
			name:                "subgroup-exclusive-topology annotation on the worker template",
			templateAnnotations: map[string]string{v1.SubGroupExclusiveKeyAnnotationKey: "rack"},
			want:                admission.Warnings{subGroupTemplateDeprecated},
		},
		{
			name:                "placementPolicy with Kueue topology annotation",
			templateAnnotations: kueue,
			groupPolicy:         policy,
			want:                admission.Warnings{kueueCombined},
		},
		{
			name:                "subgroup placementPolicy with Kueue topology annotation",
			templateAnnotations: kueue,
			subGroupPolicy:      policy,
			want:                admission.Warnings{kueueCombined},
		},
		{name: "Kueue topology annotation without exclusive placement", templateAnnotations: kueue},
	}

	r := &LeaderWorkerSetWebhook{}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			lws := wrappers.BuildLeaderWorkerSet("default").Size(4).SubGroupSize(2).Annotation(tc.annotations).Obj()
			lws.Spec.LeaderWorkerTemplate.WorkerTemplate.Annotations = tc.templateAnnotations
			lws.Spec.PlacementPolicy = testPlacementPolicy(tc.groupPolicy, tc.subGroupPolicy)
			warnings, err := r.ValidateCreate(context.Background(), lws)
			if err != nil {
				t.Fatalf("unexpected validation error: %v", err)
			}
			if diff := cmp.Diff(tc.want, warnings); diff != "" {
				t.Errorf("unexpected create warnings (-want +got):\n%s", diff)
			}
			warnings, err = r.ValidateUpdate(context.Background(), lws, lws.DeepCopy())
			if err != nil {
				t.Fatalf("unexpected validation error on update: %v", err)
			}
			if diff := cmp.Diff(tc.want, warnings); diff != "" {
				t.Errorf("unexpected update warnings (-want +got):\n%s", diff)
			}
		})
	}
}

// testPlacementPolicy builds spec.placementPolicy from optional group and
// subgroup levels, defaulting the group type as the API server does.
func testPlacementPolicy(group, subGroup *v1.SubGroupPlacementPolicy) *v1.PlacementPolicy {
	if group == nil && subGroup == nil {
		return nil
	}
	policy := &v1.PlacementPolicy{Type: v1.PlacementNone, SubGroup: subGroup}
	if group != nil {
		policy.Type, policy.Topology, policy.Scope = group.Type, group.Topology, group.Scope
	}
	return policy
}

func TestValidateSubGroupPlacementPolicyRequiresSubGroups(t *testing.T) {
	r := &LeaderWorkerSetWebhook{}
	lws := wrappers.BuildLeaderWorkerSet("default").Size(4).Obj()
	lws.Spec.PlacementPolicy = testPlacementPolicy(nil, &v1.SubGroupPlacementPolicy{Type: v1.PlacementExclusiveTopology, Topology: "rack"})
	err := r.generalValidate(lws).ToAggregate()
	if err == nil || !strings.Contains(err.Error(), "spec.placementPolicy.subGroup") || !strings.Contains(err.Error(), "requires leaderWorkerTemplate.subGroupPolicy") {
		t.Fatalf("expected subgroup placement without subGroupPolicy to be rejected, got %v", err)
	}

	lws.Spec.PlacementPolicy = testPlacementPolicy(nil, &v1.SubGroupPlacementPolicy{Type: v1.PlacementNone})
	if err := r.generalValidate(lws).ToAggregate(); err != nil {
		t.Fatalf("expected a None subgroup placement to be accepted without subGroupPolicy, got %v", err)
	}

	lws.Spec.PlacementPolicy = testPlacementPolicy(nil, &v1.SubGroupPlacementPolicy{Type: v1.PlacementExclusiveTopology, Scope: v1.PlacementScopeOwn, Topology: "rack"})
	err = r.generalValidate(lws).ToAggregate()
	if err == nil || !strings.Contains(err.Error(), "requires leaderWorkerTemplate.subGroupPolicy") {
		t.Fatalf("expected an Own-scoped subgroup placement without subGroupPolicy to be rejected, got %v", err)
	}
}
