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

package controllers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apivalidation "k8s.io/apimachinery/pkg/api/validation"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	leaderworkerset "sigs.k8s.io/lws/api/leaderworkerset/v1"
	"sigs.k8s.io/lws/test/wrappers"
)

func restartBudgetTestScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{corev1.AddToScheme, leaderworkerset.AddToScheme} {
		if err := add(scheme); err != nil {
			t.Fatal(err)
		}
	}
	return scheme
}

func chargedLeaderAnnotation(t *testing.T, leaders map[string]types.UID) string {
	t.Helper()
	tokens := make(map[string]string, len(leaders))
	for key, uid := range leaders {
		tokens[key] = chargedLeaderToken(uid)
	}
	raw, err := json.Marshal(tokens)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func TestChargedLeaderToken(t *testing.T) {
	for _, tc := range []struct {
		uid  types.UID
		want string
	}{
		{uid: "12345678-1234-4123-8123-123456789abc", want: "af16785cab34225b"},
		// Different incarnations may share a prefix; hash the entire UID.
		{uid: "12345678-1234-4123-8123-123456789abd", want: "88c656a92e4142f7"},
	} {
		if got := chargedLeaderToken(tc.uid); got != tc.want {
			t.Errorf("chargedLeaderToken(%q) = %q, want %q", tc.uid, got, tc.want)
		}
	}
}

func TestRestartBudgetTokenCapacityAndAnnotationBoundary(t *testing.T) {
	wantCounts := make(map[string]int32, 4000)
	wantLeaders := make(map[string]types.UID, 4000)
	for i := range 4000 {
		key := fmt.Sprintf("0123456789/%d", i)
		wantCounts[key] = 1
		wantLeaders[key] = types.UID(fmt.Sprintf("%08x-0000-4000-8000-%012x", i, i))
	}
	countsJSON, err := json.Marshal(wantCounts)
	if err != nil {
		t.Fatal(err)
	}
	fullUIDs, err := json.Marshal(wantLeaders)
	if err != nil {
		t.Fatal(err)
	}
	annotations := map[string]string{
		leaderworkerset.GroupRestartCountsAnnotationKey:         string(countsJSON),
		leaderworkerset.GroupRestartChargedLeadersAnnotationKey: string(fullUIDs),
	}
	if err := apivalidation.ValidateAnnotationsSize(annotations); err == nil {
		t.Fatal("full UID records for 4,000 groups must reproduce the annotation-size regression")
	}
	annotations[leaderworkerset.GroupRestartChargedLeadersAnnotationKey] = chargedLeaderAnnotation(t, wantLeaders)
	if err := apivalidation.ValidateAnnotationsSize(annotations); err != nil {
		t.Fatalf("compact tokens for 4,000 groups must fit: %v", err)
	}
	const paddingKey = "test.lws/padding"
	size := len(paddingKey)
	for key, value := range annotations {
		size += len(key) + len(value)
	}
	t.Logf("4,000 groups' count and token annotations occupy %d bytes", size-len(paddingKey))

	for _, offset := range []int{-1, 0, 1} {
		t.Run(fmt.Sprintf("limit%+d", offset), func(t *testing.T) {
			lws := wrappers.BuildLeaderWorkerSet("default").Replica(4000).Size(1).
				RestartPolicy(leaderworkerset.RecreateGroupOnPodRestart).MaxGroupRestarts(3).Obj()
			leader := wrappers.MakePodWithLabels(lws.Name, "3999", "0", lws.Namespace, 1)
			leader.UID = wantLeaders["0123456789/3999"]
			leader.Labels[leaderworkerset.RevisionKey] = "0123456789"
			leader.Status.Phase = corev1.PodRunning
			leader.Status.ContainerStatuses = []corev1.ContainerStatus{{RestartCount: 1}}
			leader.Finalizers = []string{"test.lws/retain"}
			initialCounts := make(map[string]int32, 3999)
			initialLeaders := make(map[string]types.UID, 3999)
			for key, count := range wantCounts {
				if key != "0123456789/3999" {
					initialCounts[key] = count
					initialLeaders[key] = wantLeaders[key]
				}
			}
			initialJSON, err := json.Marshal(initialCounts)
			if err != nil {
				t.Fatal(err)
			}
			lws.Annotations = map[string]string{
				leaderworkerset.GroupRestartCountsAnnotationKey:         string(initialJSON),
				leaderworkerset.GroupRestartChargedLeadersAnnotationKey: chargedLeaderAnnotation(t, initialLeaders),
				paddingKey: strings.Repeat("x", apivalidation.TotalAnnotationSizeLimitB+offset-size),
			}
			if err := apivalidation.ValidateAnnotationsSize(lws.Annotations); err != nil {
				t.Fatalf("initial object must be valid: %v", err)
			}
			updates, deletes := 0, 0
			cli := fake.NewClientBuilder().WithScheme(restartBudgetTestScheme(t)).WithObjects(lws, leader).
				WithInterceptorFuncs(interceptor.Funcs{
					Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
						updates++
						return c.Update(ctx, obj, opts...)
					},
					Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
						deletes++
						return c.Delete(ctx, obj, opts...)
					},
				}).Build()
			r := &PodReconciler{Client: cli, Record: fakeEventRecorder{}}
			deleted, result, err := r.handleRestartPolicy(t.Context(), *leader, *lws)
			var current leaderworkerset.LeaderWorkerSet
			if getErr := cli.Get(t.Context(), client.ObjectKeyFromObject(lws), &current); getErr != nil {
				t.Fatal(getErr)
			}
			if offset > 0 {
				if err == nil || !strings.Contains(err.Error(), "annotations size") || deleted || result.RequeueAfter != 0 || updates != 0 || deletes != 0 {
					t.Fatalf("overflow must surface an error without fixed-rate retries or partial updates: deleted=%t result=%+v err=%v updates=%d deletes=%d", deleted, result, err, updates, deletes)
				}
				assertRestartBudgetState(t, &current, initialCounts, initialLeaders)
			} else {
				if err != nil || !deleted || result.RequeueAfter != 0 {
					t.Fatalf("valid charge failed: deleted=%t result=%+v err=%v", deleted, result, err)
				}
				assertRestartBudgetState(t, &current, wantCounts, wantLeaders)
			}
		})
	}
}

func TestHandleRestartPolicyRepeatedWorkerEventsWithStaleLeaderCache(t *testing.T) {
	lws := wrappers.BuildLeaderWorkerSet("default").Replica(1).Size(8).
		RestartPolicy(leaderworkerset.RecreateGroupOnPodRestart).MaxGroupRestarts(3).Obj()
	leader := wrappers.MakePodWithLabels(lws.Name, "0", "0", lws.Namespace, 8)
	leader.UID = "failed-leader"
	leader.Labels[leaderworkerset.RevisionKey] = "revision-a"
	deletes := 0
	cli := fake.NewClientBuilder().WithScheme(restartBudgetTestScheme(t)).WithObjects(lws, leader).
		WithInterceptorFuncs(interceptor.Funcs{
			// Model the API server accepting deletion while the Pod cache still
			// holds the live leader, independently of the updated LWS cache.
			Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
				deletes++
				if obj.GetAnnotations()[leaderworkerset.GroupRestartBudgetExhaustedAnnotationKey] != "" {
					t.Fatal("one collective failure exhausted the restart budget")
				}
				return nil
			},
		}).Build()
	r := &PodReconciler{Client: cli, Record: fakeEventRecorder{}}
	for i := 1; i < 8; i++ {
		worker := wrappers.MakePodWithLabels(lws.Name, "0", fmt.Sprint(i), lws.Namespace, 8)
		worker.Labels[leaderworkerset.RevisionKey] = "revision-a"
		worker.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(leader, corev1.SchemeGroupVersion.WithKind("Pod"))}
		worker.Status.Phase = corev1.PodRunning
		worker.Status.ContainerStatuses = []corev1.ContainerStatus{{RestartCount: 1}}
		deleted, result, err := r.handleRestartPolicy(t.Context(), *worker, *lws)
		if err != nil || !deleted || result.RequeueAfter != 0 {
			t.Fatalf("worker %d: deleted=%t result=%+v err=%v", i, deleted, result, err)
		}
	}
	var current leaderworkerset.LeaderWorkerSet
	if err := cli.Get(t.Context(), client.ObjectKeyFromObject(lws), &current); err != nil {
		t.Fatal(err)
	}
	assertRestartBudgetState(t, &current, map[string]int32{"revision-a/0": 1}, map[string]types.UID{"revision-a/0": leader.UID})
	if deletes != 7 {
		t.Fatalf("deletion attempts=%d, want 7", deletes)
	}
}

// Multiple workers can observe an updated LWS while still seeing the old
// leader alive. The UID, rather than the Pod watch, identifies a charged failure.
func TestHandleRestartPolicyChargesBudgetOncePerGroupFailure(t *testing.T) {
	for _, tc := range []struct {
		name       string
		limit      *int32
		backoff    bool
		afterStart bool
		charged    types.UID
		wantCount  int32
	}{
		{name: "already charged", limit: ptr.To[int32](3), charged: "failed-leader", wantCount: 1},
		{name: "already charged at budget limit", limit: ptr.To[int32](1), charged: "failed-leader", wantCount: 1},
		{name: "already charged with backoff only", backoff: true, charged: "failed-leader", wantCount: 1},
		{name: "already charged before start cache catches up", limit: ptr.To[int32](3), afterStart: true, charged: "failed-leader", wantCount: 1},
		{name: "replacement leader is a new failure", limit: ptr.To[int32](3), charged: "previous-leader", wantCount: 2},
		{name: "existing count without UID remains usable", limit: ptr.To[int32](3), wantCount: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			scheme := restartBudgetTestScheme(t)
			lws := wrappers.BuildLeaderWorkerSet("default").Replica(1).Size(3).
				RestartPolicy(leaderworkerset.RecreateGroupOnPodRestart).Obj()
			lws.Spec.LeaderWorkerTemplate.MaxGroupRestarts = tc.limit
			if tc.backoff {
				lws.Spec.LeaderWorkerTemplate.RestartBackoff = &leaderworkerset.RestartBackoff{BaseSeconds: ptr.To[int32](60)}
			}
			if tc.afterStart {
				lws.Spec.LeaderWorkerTemplate.RestartPolicy = leaderworkerset.RecreateGroupAfterStart
			}
			lws.Annotations = map[string]string{leaderworkerset.GroupRestartCountsAnnotationKey: `{"revision-a/0":1}`}
			if tc.charged != "" {
				lws.Annotations[leaderworkerset.GroupRestartChargedLeadersAnnotationKey] = chargedLeaderAnnotation(t, map[string]types.UID{"revision-a/0": tc.charged})
			}
			leader := wrappers.MakePodWithLabels(lws.Name, "0", "0", lws.Namespace, 3)
			leader.UID = "failed-leader"
			leader.Labels[leaderworkerset.RevisionKey] = "revision-a"
			leader.CreationTimestamp = metav1.Now()
			leader.Finalizers = []string{"test.lws/retain"}
			worker := wrappers.MakePodWithLabels(lws.Name, "0", "1", lws.Namespace, 3)
			worker.Labels[leaderworkerset.RevisionKey] = "revision-a"
			worker.Status.ContainerStatuses = []corev1.ContainerStatus{{RestartCount: 1}}
			worker.Status.Phase = corev1.PodRunning
			worker.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(leader, corev1.SchemeGroupVersion.WithKind("Pod"))}
			cli := fake.NewClientBuilder().WithScheme(scheme).WithObjects(lws, leader, worker).Build()
			r := &PodReconciler{Client: cli, Record: fakeEventRecorder{}}
			deleted, result, err := r.handleRestartPolicy(t.Context(), *worker, *lws)
			if err != nil || !deleted || result.RequeueAfter != 0 {
				t.Fatalf("handleRestartPolicy() = (%t, %+v, %v), want immediate deletion", deleted, result, err)
			}
			var got leaderworkerset.LeaderWorkerSet
			if err := cli.Get(t.Context(), client.ObjectKeyFromObject(lws), &got); err != nil {
				t.Fatal(err)
			}
			assertRestartBudgetState(t, &got, map[string]int32{"revision-a/0": tc.wantCount}, map[string]types.UID{"revision-a/0": leader.UID})
			var terminating corev1.Pod
			if err := cli.Get(t.Context(), client.ObjectKeyFromObject(leader), &terminating); err != nil {
				t.Fatal(err)
			}
			if terminating.DeletionTimestamp == nil || terminating.Annotations[leaderworkerset.GroupRestartBudgetExhaustedAnnotationKey] == "true" {
				t.Fatalf("expected a deleting leader without exhaustion, got %+v", terminating.ObjectMeta)
			}
		})
	}
}

func TestHandleRestartPolicyRetriesDeletionAfterPersistingCharge(t *testing.T) {
	scheme := restartBudgetTestScheme(t)
	lws := wrappers.BuildLeaderWorkerSet("default").Replica(1).Size(1).
		RestartPolicy(leaderworkerset.RecreateGroupOnPodRestart).MaxGroupRestarts(1).Obj()
	lws.Spec.LeaderWorkerTemplate.RestartBackoff = &leaderworkerset.RestartBackoff{BaseSeconds: ptr.To[int32](60)}
	leader := wrappers.MakePodWithLabels(lws.Name, "0", "0", lws.Namespace, 1)
	leader.UID = "failed-leader"
	leader.Labels[leaderworkerset.RevisionKey] = "revision-a"
	leader.CreationTimestamp = metav1.NewTime(time.Now().Add(-90 * time.Second))
	leader.Status.ContainerStatuses = []corev1.ContainerStatus{{RestartCount: 1}}
	leader.Status.Phase = corev1.PodRunning
	leader.Finalizers = []string{"test.lws/retain"}
	deleteErr := errors.New("temporary delete failure")
	deleteCalls := 0
	cli := fake.NewClientBuilder().WithScheme(scheme).WithObjects(lws, leader).
		WithInterceptorFuncs(interceptor.Funcs{
			Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
				deleteCalls++
				var current leaderworkerset.LeaderWorkerSet
				if err := c.Get(ctx, client.ObjectKeyFromObject(lws), &current); err != nil {
					t.Fatal(err)
				}
				// Both values must already be durable before either delete attempt.
				assertRestartBudgetState(t, &current, map[string]int32{"revision-a/0": 1}, map[string]types.UID{"revision-a/0": leader.UID})
				if deleteCalls == 1 {
					return deleteErr
				}
				return c.Delete(ctx, obj, opts...)
			},
		}).Build()
	r := &PodReconciler{Client: cli, Record: fakeEventRecorder{}}
	if _, _, err := r.handleRestartPolicy(t.Context(), *leader, *lws); !errors.Is(err, deleteErr) {
		t.Fatalf("first reconcile error = %v, want delete error", err)
	}
	deleted, result, err := r.handleRestartPolicy(t.Context(), *leader, *lws)
	if err != nil || !deleted || result.RequeueAfter != 0 || deleteCalls != 2 {
		t.Fatalf("retry = (%t, %+v, %v), deletes=%d; want deletion without exhaustion or backoff", deleted, result, err, deleteCalls)
	}
	var terminating corev1.Pod
	if err := cli.Get(t.Context(), client.ObjectKeyFromObject(leader), &terminating); err != nil {
		t.Fatal(err)
	}
	if terminating.DeletionTimestamp == nil || terminating.Annotations[leaderworkerset.GroupRestartBudgetExhaustedAnnotationKey] != "" {
		t.Fatalf("retry must delete the leader without exhausting its budget: %+v", terminating.ObjectMeta)
	}
}

func TestHandleRestartPolicyDeletesOnlyObservedLeader(t *testing.T) {
	for _, state := range []string{"deleting", "gone", "replaced"} {
		t.Run(state, func(t *testing.T) {
			scheme := restartBudgetTestScheme(t)
			lws := wrappers.BuildLeaderWorkerSet("default").Replica(1).Size(1).
				RestartPolicy(leaderworkerset.RecreateGroupOnPodRestart).MaxGroupRestarts(1).Obj()
			lws.Annotations = map[string]string{
				leaderworkerset.GroupRestartCountsAnnotationKey:         `{"revision-a/0":1}`,
				leaderworkerset.GroupRestartChargedLeadersAnnotationKey: chargedLeaderAnnotation(t, map[string]types.UID{"revision-a/0": "failed-leader"}),
			}
			cached := wrappers.MakePodWithLabels(lws.Name, "0", "0", lws.Namespace, 1)
			cached.UID = "failed-leader"
			cached.Labels[leaderworkerset.RevisionKey] = "revision-a"
			cached.Status.ContainerStatuses = []corev1.ContainerStatus{{RestartCount: 1}}
			cached.Status.Phase = corev1.PodRunning
			live := cached.DeepCopy()
			objects := []client.Object{lws}
			if state == "deleting" {
				live.Finalizers = []string{"test.lws/retain"}
				now := metav1.Now()
				live.DeletionTimestamp = &now
			} else if state == "replaced" {
				live.UID = "replacement-leader"
			}
			if state != "gone" {
				objects = append(objects, live)
			}
			deleteCalls := 0
			cli := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).
				WithInterceptorFuncs(interceptor.Funcs{
					Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
						if pod, ok := obj.(*corev1.Pod); ok {
							*pod = *cached.DeepCopy()
							return nil
						}
						return c.Get(ctx, key, obj, opts...)
					},
					Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
						deleteCalls++
						options := (&client.DeleteOptions{}).ApplyOptions(opts)
						if options.Preconditions == nil || ptr.Deref(options.Preconditions.UID, "") != cached.UID {
							t.Fatalf("missing observed leader UID precondition: %+v", options.Preconditions)
						}
						// The fake client does not enforce UID preconditions.
						if state == "replaced" {
							return apierrors.NewConflict(corev1.Resource("pods"), obj.GetName(), errors.New("UID precondition failed"))
						}
						return c.Delete(ctx, obj, opts...)
					},
				}).Build()
			r := &PodReconciler{Client: cli, Record: fakeEventRecorder{}}
			deleted, _, err := r.handleRestartPolicy(t.Context(), *cached, *lws)
			if err != nil || !deleted || deleteCalls != 1 {
				t.Fatalf("reconcile = (%t, %v), deletes=%d", deleted, err, deleteCalls)
			}
			var current leaderworkerset.LeaderWorkerSet
			if err := cli.Get(t.Context(), client.ObjectKeyFromObject(lws), &current); err != nil {
				t.Fatal(err)
			}
			assertRestartBudgetState(t, &current, map[string]int32{"revision-a/0": 1}, map[string]types.UID{"revision-a/0": cached.UID})
			if state == "replaced" {
				var pods corev1.PodList
				if err := cli.List(t.Context(), &pods); err != nil {
					t.Fatal(err)
				}
				if len(pods.Items) != 1 || pods.Items[0].UID != live.UID || pods.Items[0].DeletionTimestamp != nil {
					t.Fatalf("replacement leader was affected: %+v", pods.Items)
				}
			}
		})
	}
}

func TestPersistGroupRestartCountDeduplicatesAfterConflict(t *testing.T) {
	scheme := restartBudgetTestScheme(t)
	lws := wrappers.BuildLeaderWorkerSet("default").MaxGroupRestarts(3).Obj()
	leader := wrappers.MakePodWithLabels(lws.Name, "0", "0", lws.Namespace, 1)
	leader.UID = "failed-leader"
	leader.Labels[leaderworkerset.RevisionKey] = "revision-a"
	updates := 0
	cli := fake.NewClientBuilder().WithScheme(scheme).WithObjects(lws, leader).
		WithInterceptorFuncs(interceptor.Funcs{
			Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
				updates++
				if updates != 1 {
					t.Fatal("reconcile tried to write a second charge after conflict")
				}
				// Another worker commits the same failure and another group's
				// counter after this reconcile read the cached LWS.
				var current leaderworkerset.LeaderWorkerSet
				if err := c.Get(ctx, client.ObjectKeyFromObject(lws), &current); err != nil {
					return err
				}
				current.Annotations = map[string]string{
					leaderworkerset.GroupRestartCountsAnnotationKey:         `{"revision-a/0":1,"revision-a/1":2}`,
					leaderworkerset.GroupRestartChargedLeadersAnnotationKey: chargedLeaderAnnotation(t, map[string]types.UID{"revision-a/0": "failed-leader", "revision-a/1": "other-leader"}),
				}
				if err := c.Update(ctx, &current); err != nil {
					return err
				}
				return apierrors.NewConflict(leaderworkerset.Resource("leaderworkersets"), obj.GetName(), errors.New("stale resource version"))
			},
		}).Build()
	r := &PodReconciler{Client: cli}
	if _, err := r.chargeGroupRestart(t.Context(), lws, leader); err != nil {
		t.Fatal(err)
	}
	// A later reconcile sees the increased count but the same leader UID.
	if _, err := r.chargeGroupRestart(t.Context(), lws, leader); err != nil {
		t.Fatal(err)
	}
	var current leaderworkerset.LeaderWorkerSet
	if err := cli.Get(t.Context(), client.ObjectKeyFromObject(lws), &current); err != nil {
		t.Fatal(err)
	}
	assertRestartBudgetState(t, &current,
		map[string]int32{"revision-a/0": 1, "revision-a/1": 2},
		map[string]types.UID{"revision-a/0": leader.UID, "revision-a/1": "other-leader"})
	if updates != 1 {
		t.Fatalf("update attempts = %d, want 1", updates)
	}
}

func mustGet[T client.Object](t *testing.T, c client.Reader, key client.ObjectKey, obj T) T {
	t.Helper()
	if err := c.Get(t.Context(), key, obj); err != nil {
		t.Fatal(err)
	}
	return obj
}

func seedLWSChargeConflict(t *testing.T, ctx context.Context, c client.WithWatch, lws *leaderworkerset.LeaderWorkerSet, chargedUID types.UID, deleting bool) error {
	t.Helper()
	cur := mustGet(t, c, client.ObjectKeyFromObject(lws), &leaderworkerset.LeaderWorkerSet{})
	cur.Annotations = map[string]string{leaderworkerset.GroupRestartCountsAnnotationKey: `{"revision-a/0":1}`}
	if chargedUID != "" {
		cur.Annotations[leaderworkerset.GroupRestartChargedLeadersAnnotationKey] = chargedLeaderAnnotation(t, map[string]types.UID{"revision-a/0": chargedUID})
	}
	if deleting {
		cur.Finalizers = []string{"test.lws/retain"}
	}
	if err := c.Update(ctx, cur); err != nil {
		return err
	}
	if deleting {
		if err := c.Delete(ctx, cur); err != nil {
			return err
		}
	}
	return apierrors.NewConflict(leaderworkerset.Resource("leaderworkersets"), lws.Name, errors.New("stale"))
}

func replaceTestLeader(ctx context.Context, c client.WithWatch, lws *leaderworkerset.LeaderWorkerSet, oldLeader *corev1.Pod) error {
	if err := c.Delete(ctx, oldLeader.DeepCopy()); err != nil {
		return err
	}
	rep := podCtrlRestartedLeader(lws, 0)
	rep.UID, rep.Status.ContainerStatuses, rep.Finalizers = "replacement-leader", nil, []string{"test.lws/retain"}
	return c.Create(ctx, rep)
}

func TestHandleRestartPolicyStaleLWSCacheDoesNotBypassBudgetOrDropCharge(t *testing.T) {
	for _, tc := range []struct {
		name                                    string
		limit                                   *int32
		backoff                                 *leaderworkerset.RestartBackoff
		leaderAge                               time.Duration
		existingLeader, wantChargedUID          types.UID // empty existingLeader models post-claimGroupRestartCountForHashLeader annotation state (count without charged token)
		deletingLWS, wantExhausted, wantBackoff bool
		wantCount                               int32
	}{
		{name: "maxGroupRestarts exhausted on latest LWS", limit: ptr.To[int32](1), existingLeader: "previous-leader", wantExhausted: true, wantCount: 1, wantChargedUID: "previous-leader"},
		{name: "hash handoff at maxGroupRestarts limit", limit: ptr.To[int32](1), wantExhausted: true, wantCount: 1},
		{name: "next incarnation failure charged instead of dropped", limit: ptr.To[int32](3), existingLeader: "previous-leader", wantCount: 2, wantChargedUID: "current-leader"},
		{name: "hash handoff next incarnation failure charged", limit: ptr.To[int32](3), wantCount: 2, wantChargedUID: "current-leader"},
		{name: "restartBackoff honors latest count", backoff: &leaderworkerset.RestartBackoff{BaseSeconds: ptr.To[int32](10), CapSeconds: ptr.To[int32](300)}, leaderAge: 15 * time.Second, existingLeader: "previous-leader", wantBackoff: true, wantCount: 1, wantChargedUID: "previous-leader"},
		{name: "deleting LWS on conflict retry stops cleanly", limit: ptr.To[int32](3), existingLeader: "previous-leader", deletingLWS: true, wantCount: 1, wantChargedUID: "previous-leader"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			lws := wrappers.BuildLeaderWorkerSet("default").Replica(1).Size(1).RestartPolicy(leaderworkerset.RecreateGroupOnPodRestart).Obj()
			lws.Spec.LeaderWorkerTemplate.MaxGroupRestarts, lws.Spec.LeaderWorkerTemplate.RestartBackoff = tc.limit, tc.backoff
			age := tc.leaderAge
			if age == 0 {
				age = 5 * time.Minute
			}
			leader := podCtrlRestartedLeader(lws, age)
			leader.UID, leader.Finalizers = "current-leader", []string{"test.lws/retain"}
			stale := true
			cli := fake.NewClientBuilder().WithScheme(restartBudgetTestScheme(t)).WithObjects(lws, leader).WithInterceptorFuncs(interceptor.Funcs{
				Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
					if _, ok := obj.(*leaderworkerset.LeaderWorkerSet); ok && stale {
						stale = false
						return seedLWSChargeConflict(t, ctx, c, lws, tc.existingLeader, tc.deletingLWS)
					}
					return c.Update(ctx, obj, opts...)
				},
			}).Build()
			deleted, result, err := (&PodReconciler{Client: cli, Record: fakeEventRecorder{}}).handleRestartPolicy(t.Context(), *leader, *lws)
			if err != nil {
				t.Fatalf("handleRestartPolicy() error = %v", err)
			}
			wantCharged := map[string]types.UID{}
			if tc.wantChargedUID != "" {
				wantCharged["revision-a/0"] = tc.wantChargedUID
			}
			assertRestartBudgetState(t, mustGet(t, cli, client.ObjectKeyFromObject(lws), &leaderworkerset.LeaderWorkerSet{}), map[string]int32{"revision-a/0": tc.wantCount}, wantCharged)
			got := mustGet(t, cli, client.ObjectKeyFromObject(leader), &corev1.Pod{})
			switch {
			case tc.deletingLWS:
				if !deleted || result.RequeueAfter != 0 || got.DeletionTimestamp != nil {
					t.Fatalf("deleting LWS must stop without deleting leader: deleted=%t result=%+v del=%v", deleted, result, got.DeletionTimestamp)
				}
			case tc.wantExhausted:
				if !deleted || got.Annotations[leaderworkerset.GroupRestartBudgetExhaustedAnnotationKey] != "true" {
					t.Fatalf("expected exhausted termination: deleted=%t ann=%+v", deleted, got.Annotations)
				}
			case tc.wantBackoff:
				if deleted || result.RequeueAfter <= 0 || got.DeletionTimestamp != nil || got.Annotations[leaderworkerset.GroupRecreatePendingAnnotationKey] == "" {
					t.Fatalf("expected backoff pending without delete: deleted=%t result=%+v ann=%+v", deleted, result, got.Annotations)
				}
			default:
				if !deleted || result.RequeueAfter != 0 || got.DeletionTimestamp == nil || got.Annotations[leaderworkerset.GroupRestartBudgetExhaustedAnnotationKey] != "" {
					t.Fatalf("expected non-exhausted deletion: deleted=%t result=%+v ann=%+v", deleted, result, got.Annotations)
				}
			}
		})
	}
}

// TestHandleRestartPolicyUnsetCachedBudgetSkipsLiveEvaluation covers an informer
// snapshot that still has neither maxGroupRestarts nor restartBackoff while the
// live LWS has just enabled one of them. The cached fields gate chargeGroupRestart,
// so this reconcile recreates the leader. The informer update enforces the new
// setting on the next reconcile.
func TestHandleRestartPolicyUnsetCachedBudgetSkipsLiveEvaluation(t *testing.T) {
	for _, tc := range []struct {
		name      string
		limit     *int32
		backoff   *leaderworkerset.RestartBackoff
		leaderAge time.Duration
	}{
		{name: "maxGroupRestarts zero enabled only on the live LWS", limit: ptr.To[int32](0)},
		{name: "restartBackoff enabled only on the live LWS", backoff: &leaderworkerset.RestartBackoff{BaseSeconds: ptr.To[int32](10), CapSeconds: ptr.To[int32](300)}, leaderAge: 2 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cached := wrappers.BuildLeaderWorkerSet("default").Replica(1).Size(1).
				RestartPolicy(leaderworkerset.RecreateGroupOnPodRestart).Obj()
			if cached.Spec.LeaderWorkerTemplate.MaxGroupRestarts != nil || cached.Spec.LeaderWorkerTemplate.RestartBackoff != nil {
				t.Fatal("informer snapshot must leave maxGroupRestarts and restartBackoff unset")
			}
			live := cached.DeepCopy()
			live.Spec.LeaderWorkerTemplate.MaxGroupRestarts = tc.limit
			live.Spec.LeaderWorkerTemplate.RestartBackoff = tc.backoff
			age := tc.leaderAge
			if age == 0 {
				age = 5 * time.Minute
			}
			leader := podCtrlRestartedLeader(live, age)
			leader.UID, leader.Finalizers = "current-leader", []string{"test.lws/retain"}
			base := fake.NewClientBuilder().WithScheme(restartBudgetTestScheme(t)).WithObjects(live, leader).Build()
			reads := &restartBudgetGetCounter{Reader: base}
			// r.Get follows the informer, which has not yet observed the new budget or backoff.
			var cachedLWSGets int
			cli := interceptor.NewClient(base, interceptor.Funcs{
				Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if target, ok := obj.(*leaderworkerset.LeaderWorkerSet); ok {
						cachedLWSGets++
						cached.DeepCopyInto(target)
						return nil
					}
					return c.Get(ctx, key, obj, opts...)
				},
			})
			deleted, result, err := (&PodReconciler{Client: cli, apiReader: reads, Record: fakeEventRecorder{}}).handleRestartPolicy(t.Context(), *leader, *cached)
			if err != nil {
				t.Fatalf("handleRestartPolicy() error = %v", err)
			}
			if cachedLWSGets != 1 || reads.lws != 0 || reads.pods != 0 {
				t.Fatalf("unexpected LWS/Pod reads: cachedLWSGets=%d liveLWSGets=%d livePodGets=%d", cachedLWSGets, reads.lws, reads.pods)
			}
			gotLWS := mustGet(t, base, client.ObjectKeyFromObject(live), &leaderworkerset.LeaderWorkerSet{})
			if diff := cmp.Diff(tc.limit, gotLWS.Spec.LeaderWorkerTemplate.MaxGroupRestarts); diff != "" {
				t.Fatalf("live maxGroupRestarts mismatch (-want,+got):\n%s", diff)
			}
			if diff := cmp.Diff(tc.backoff, gotLWS.Spec.LeaderWorkerTemplate.RestartBackoff); diff != "" {
				t.Fatalf("live restartBackoff mismatch (-want,+got):\n%s", diff)
			}
			assertRestartBudgetState(t, gotLWS, map[string]int32{}, map[string]types.UID{})
			got := mustGet(t, base, client.ObjectKeyFromObject(leader), &corev1.Pod{})
			if !deleted || result.RequeueAfter != 0 || got.DeletionTimestamp == nil ||
				got.Annotations[leaderworkerset.GroupRestartBudgetExhaustedAnnotationKey] != "" ||
				got.Annotations[leaderworkerset.GroupRecreatePendingAnnotationKey] != "" {
				t.Fatalf("expected an immediate recreation while the cache has neither field: deleted=%t result=%+v ann=%+v del=%v", deleted, result, got.Annotations, got.DeletionTimestamp)
			}
		})
	}
}

// TestHandleRestartPolicyExhaustedLiveLeaderUsesCurrentResourceVersion covers a
// cached leader that does not yet show the exhausted annotation while the live
// Pod does. terminateExhaustedGroup must patch the live resourceVersion.
func TestHandleRestartPolicyExhaustedLiveLeaderUsesCurrentResourceVersion(t *testing.T) {
	lws := wrappers.BuildLeaderWorkerSet("default").Replica(1).Size(1).
		RestartPolicy(leaderworkerset.RecreateGroupOnPodRestart).MaxGroupRestarts(3).Obj()
	leader := podCtrlRestartedLeader(lws, 5*time.Minute)
	leader.UID, leader.Finalizers = "current-leader", []string{"test.lws/retain"}
	base := fake.NewClientBuilder().WithScheme(restartBudgetTestScheme(t)).WithObjects(lws, leader).Build()
	key := client.ObjectKeyFromObject(leader)
	stale := mustGet(t, base, key, &corev1.Pod{})
	live := stale.DeepCopy()
	if live.Annotations == nil {
		live.Annotations = map[string]string{}
	}
	live.Annotations[leaderworkerset.GroupRestartBudgetExhaustedAnnotationKey] = "true"
	if err := base.Update(t.Context(), live); err != nil {
		t.Fatal(err)
	}
	live = mustGet(t, base, key, &corev1.Pod{})
	if stale.ResourceVersion == live.ResourceVersion || live.Annotations[leaderworkerset.GroupRestartBudgetExhaustedAnnotationKey] != "true" {
		t.Fatalf("fixture resourceVersion did not advance: stale=%s live=%s", stale.ResourceVersion, live.ResourceVersion)
	}
	var patchedRV string
	cli := interceptor.NewClient(base, interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if pod, ok := obj.(*corev1.Pod); ok && key == client.ObjectKeyFromObject(stale) {
				stale.DeepCopyInto(pod)
				return nil
			}
			return c.Get(ctx, key, obj, opts...)
		},
		Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
			if _, ok := obj.(*corev1.Pod); ok {
				patchedRV = obj.GetResourceVersion()
			}
			return c.Patch(ctx, obj, patch, opts...)
		},
	})
	deleted, result, err := (&PodReconciler{Client: cli, apiReader: base, Record: fakeEventRecorder{}}).handleRestartPolicy(t.Context(), *stale, *lws)
	if err != nil {
		t.Fatalf("handleRestartPolicy() error = %v, want the live resourceVersion to patch", err)
	}
	if patchedRV != live.ResourceVersion {
		t.Fatalf("patched resourceVersion = %q, want live %q (stale %q)", patchedRV, live.ResourceVersion, stale.ResourceVersion)
	}
	got := mustGet(t, base, key, &corev1.Pod{})
	if !deleted || result.RequeueAfter != 0 || got.DeletionTimestamp == nil ||
		got.Annotations[leaderworkerset.GroupRestartBudgetExhaustedAnnotationKey] != "true" ||
		!controllerutil.ContainsFinalizer(got, leaderworkerset.GroupRestartBudgetCleanupFinalizer) {
		t.Fatalf("expected exhausted termination of the live leader: deleted=%t result=%+v ann=%+v del=%v finalizers=%v", deleted, result, got.Annotations, got.DeletionTimestamp, got.Finalizers)
	}
}

// TestChargeGroupRestartReadsCachedLWSUntilConflict checks that a backoff
// reconcile does not GET the LeaderWorkerSet from the live reader, and that a
// conflict retries against it.
func TestChargeGroupRestartReadsCachedLWSUntilConflict(t *testing.T) {
	t.Run("backoff does not read the live LWS", func(t *testing.T) {
		lws := wrappers.BuildLeaderWorkerSet("default").Replica(1).Size(1).
			RestartPolicy(leaderworkerset.RecreateGroupOnPodRestart).RestartBackoff(ptr.To[int32](10), ptr.To[int32](300)).Obj()
		leader := podCtrlRestartedLeader(lws, 2*time.Second)
		leader.UID, leader.Finalizers = "current-leader", []string{"test.lws/retain"}
		base := fake.NewClientBuilder().WithScheme(restartBudgetTestScheme(t)).WithObjects(lws, leader).Build()
		reads := &restartBudgetGetCounter{Reader: base}
		deleted, result, err := (&PodReconciler{Client: base, apiReader: reads, Record: fakeEventRecorder{}}).handleRestartPolicy(t.Context(), *leader, *lws)
		if err != nil {
			t.Fatal(err)
		}
		got := mustGet(t, base, client.ObjectKeyFromObject(leader), &corev1.Pod{})
		if deleted || result.RequeueAfter <= 0 || got.DeletionTimestamp != nil || reads.lws != 0 || reads.pods != 0 {
			t.Fatalf("backoff read the live client: deleted=%t result=%+v del=%v lwsGets=%d podGets=%d", deleted, result, got.DeletionTimestamp, reads.lws, reads.pods)
		}
	})

	t.Run("conflict retries against the live LWS", func(t *testing.T) {
		lws := wrappers.BuildLeaderWorkerSet("default").Replica(1).Size(1).
			RestartPolicy(leaderworkerset.RecreateGroupOnPodRestart).MaxGroupRestarts(3).Obj()
		leader := podCtrlRestartedLeader(lws, 5*time.Minute)
		leader.UID, leader.Finalizers = "current-leader", []string{"test.lws/retain"}
		conflicts := 0
		base := fake.NewClientBuilder().WithScheme(restartBudgetTestScheme(t)).WithObjects(lws, leader).WithInterceptorFuncs(interceptor.Funcs{
			Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
				if _, ok := obj.(*leaderworkerset.LeaderWorkerSet); ok && conflicts == 0 {
					conflicts++
					return seedLWSChargeConflict(t, ctx, c, lws, "previous-leader", false)
				}
				return c.Update(ctx, obj, opts...)
			},
		}).Build()
		stale := mustGet(t, base, client.ObjectKeyFromObject(lws), &leaderworkerset.LeaderWorkerSet{})
		reads := &restartBudgetGetCounter{Reader: base}
		cli := interceptor.NewClient(base, interceptor.Funcs{
			Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if target, ok := obj.(*leaderworkerset.LeaderWorkerSet); ok {
					stale.DeepCopyInto(target)
					return nil
				}
				return c.Get(ctx, key, obj, opts...)
			},
		})
		deleted, result, err := (&PodReconciler{Client: cli, apiReader: reads, Record: fakeEventRecorder{}}).handleRestartPolicy(t.Context(), *leader, *stale)
		if err != nil {
			t.Fatalf("handleRestartPolicy() error = %v", err)
		}
		if reads.lws != 1 {
			t.Fatalf("live LWS gets = %d, want 1 conflict retry", reads.lws)
		}
		got := mustGet(t, base, client.ObjectKeyFromObject(leader), &corev1.Pod{})
		if !deleted || result.RequeueAfter != 0 || got.DeletionTimestamp == nil || got.Annotations[leaderworkerset.GroupRestartBudgetExhaustedAnnotationKey] != "" {
			t.Fatalf("expected the retried charge to delete the leader: deleted=%t result=%+v ann=%+v", deleted, result, got.Annotations)
		}
		assertRestartBudgetState(t, mustGet(t, base, client.ObjectKeyFromObject(lws), &leaderworkerset.LeaderWorkerSet{}),
			map[string]int32{"revision-a/0": 2},
			map[string]types.UID{"revision-a/0": leader.UID})
	})
}

type restartBudgetGetCounter struct {
	client.Reader
	lws, pods int
}

func (c *restartBudgetGetCounter) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	switch obj.(type) {
	case *leaderworkerset.LeaderWorkerSet:
		c.lws++
	case *corev1.Pod:
		c.pods++
	}
	return c.Reader.Get(ctx, key, obj, opts...)
}

func TestHandleRestartPolicyBackoffDoesNotMarkSameNameReplacement(t *testing.T) {
	lws := wrappers.BuildLeaderWorkerSet("default").Replica(1).Size(1).
		RestartPolicy(leaderworkerset.RecreateGroupOnPodRestart).RestartBackoff(ptr.To[int32](10), ptr.To[int32](300)).Obj()
	oldLeader, stale := podCtrlRestartedLeader(lws, 15*time.Second), true
	oldLeader.UID = "old-leader"
	cli := fake.NewClientBuilder().WithScheme(restartBudgetTestScheme(t)).WithObjects(lws, oldLeader).WithInterceptorFuncs(interceptor.Funcs{
		Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
			if _, ok := obj.(*leaderworkerset.LeaderWorkerSet); ok && stale {
				stale = false
				if err := replaceTestLeader(ctx, c, lws, oldLeader); err != nil {
					return err
				}
				return seedLWSChargeConflict(t, ctx, c, lws, "earlier-leader", false)
			}
			return c.Update(ctx, obj, opts...)
		},
	}).Build()
	r, key := &PodReconciler{Client: cli, Record: fakeEventRecorder{}}, client.ObjectKeyFromObject(oldLeader)
	if _, _, err := r.handleRestartPolicy(t.Context(), *mustGet(t, cli, key, &corev1.Pod{}), *lws); !apierrors.IsConflict(err) {
		t.Fatalf("handleRestartPolicy() error = %v, want conflict", err)
	}
	live := mustGet(t, cli, key, &corev1.Pod{})
	if live.UID != "replacement-leader" || live.Annotations[leaderworkerset.GroupRecreatePendingAnnotationKey] != "" || live.DeletionTimestamp != nil {
		t.Fatalf("replacement leader was modified: %+v", live.ObjectMeta)
	}
	// After the 20s backoff window elapses, the healthy replacement must stay alive.
	live.CreationTimestamp = metav1.NewTime(time.Now().Add(-60 * time.Second))
	if err := cli.Update(t.Context(), live); err != nil {
		t.Fatal(err)
	}
	if deleted, result, err := r.handleRestartPolicy(t.Context(), *live, *mustGet(t, cli, client.ObjectKeyFromObject(lws), &leaderworkerset.LeaderWorkerSet{})); err != nil || deleted || result.RequeueAfter != 0 {
		t.Fatalf("after backoff elapsed: (%t, %+v, %v)", deleted, result, err)
	}
	if live = mustGet(t, cli, key, &corev1.Pod{}); live.UID != "replacement-leader" || live.DeletionTimestamp != nil {
		t.Fatalf("healthy replacement was affected after backoff: %+v", live.ObjectMeta)
	}
}

func TestHandleRestartPolicyConflictRetryDoesNotChargeReplacedLeader(t *testing.T) {
	for _, tc := range []struct {
		name                          string
		useStalePodCache, lagLWSCache bool
	}{
		{name: "replacement observed before commit"},
		{name: "stale pod cache bypassed by live apiReader", useStalePodCache: true},
		{name: "stale LWS cache bypassed by live apiReader", lagLWSCache: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			lws := wrappers.BuildLeaderWorkerSet("default").Replica(1).Size(1).
				RestartPolicy(leaderworkerset.RecreateGroupOnPodRestart).MaxGroupRestarts(2).Obj()
			oldLeader, stale := podCtrlRestartedLeader(lws, 5*time.Minute), true
			oldLeader.UID = "old-leader"
			staleLWS := lws.DeepCopy()
			base := fake.NewClientBuilder().WithScheme(restartBudgetTestScheme(t)).WithObjects(lws, oldLeader).WithInterceptorFuncs(interceptor.Funcs{
				Delete: enforceDeleteUIDPrecondition().Delete,
				Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
					if _, ok := obj.(*leaderworkerset.LeaderWorkerSet); ok && stale {
						stale = false
						if err := replaceTestLeader(ctx, c, lws, oldLeader); err != nil {
							return err
						}
						return seedLWSChargeConflict(t, ctx, c, lws, "earlier-leader", false)
					}
					return c.Update(ctx, obj, opts...)
				},
			}).Build()
			if tc.lagLWSCache {
				// Freeze the informer snapshot, including its resourceVersion, before the charge.
				if err := base.Get(t.Context(), client.ObjectKeyFromObject(lws), staleLWS); err != nil {
					t.Fatal(err)
				}
			}
			cli := interceptor.NewClient(base, interceptor.Funcs{
				Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if pod, ok := obj.(*corev1.Pod); ok && tc.useStalePodCache {
						*pod = *oldLeader.DeepCopy()
						return nil
					}
					if target, ok := obj.(*leaderworkerset.LeaderWorkerSet); ok && tc.lagLWSCache {
						staleLWS.DeepCopyInto(target)
						return nil
					}
					return c.Get(ctx, key, obj, opts...)
				},
			})
			r, lwsKey, leaderKey := &PodReconciler{Client: cli, apiReader: base, Record: fakeEventRecorder{}}, client.ObjectKeyFromObject(lws), client.ObjectKeyFromObject(oldLeader)
			if deleted, result, err := r.handleRestartPolicy(t.Context(), *oldLeader, *lws); err != nil || !deleted || result.RequeueAfter != 0 {
				t.Fatalf("handleRestartPolicy() = (%t, %+v, %v), want clean stop", deleted, result, err)
			}
			assertRestartBudgetState(t, mustGet(t, base, lwsKey, &leaderworkerset.LeaderWorkerSet{}), map[string]int32{"revision-a/0": 1}, map[string]types.UID{"revision-a/0": "earlier-leader"})
			rep := mustGet(t, base, leaderKey, &corev1.Pod{})
			if rep.UID != "replacement-leader" || rep.DeletionTimestamp != nil {
				t.Fatalf("healthy replacement affected: %+v", rep.ObjectMeta)
			}
			// A subsequent real failure of the replacement leader must still charge and recreate.
			// The lagging cache still shows the pre-charge LeaderWorkerSet, so the update conflicts
			// and the retry reads the live count instead of trusting that snapshot.
			rep.Status.ContainerStatuses = []corev1.ContainerStatus{{RestartCount: 1}}
			if err := base.Status().Update(t.Context(), rep); err != nil {
				t.Fatal(err)
			}
			liveRec := r
			if tc.useStalePodCache {
				liveRec = &PodReconciler{Client: base, apiReader: base, Record: fakeEventRecorder{}}
			}
			if deleted, result, err := liveRec.handleRestartPolicy(t.Context(), *rep, *mustGet(t, base, lwsKey, &leaderworkerset.LeaderWorkerSet{})); err != nil || !deleted || result.RequeueAfter != 0 {
				t.Fatalf("replacement failure = (%t, %+v, %v), want normal recreation", deleted, result, err)
			}
			assertRestartBudgetState(t, mustGet(t, base, lwsKey, &leaderworkerset.LeaderWorkerSet{}), map[string]int32{"revision-a/0": 2}, map[string]types.UID{"revision-a/0": "replacement-leader"})
			if rep = mustGet(t, base, leaderKey, &corev1.Pod{}); rep.DeletionTimestamp == nil || rep.Annotations[leaderworkerset.GroupRestartBudgetExhaustedAnnotationKey] != "" {
				t.Fatalf("expected non-exhausted deletion of replacement, got %+v", rep.ObjectMeta)
			}
		})
	}
}

func TestHandleRestartPolicyRetainsChargeWhenDeleteReturnsNotFoundOrConflict(t *testing.T) {
	for _, tc := range []struct {
		name      string
		deleteErr error
	}{
		{name: "NotFound", deleteErr: apierrors.NewNotFound(corev1.Resource("pods"), "test-sample-0")},
		{name: "Conflict", deleteErr: apierrors.NewConflict(corev1.Resource("pods"), "test-sample-0", errors.New("UID mismatch"))},
	} {
		t.Run(tc.name, func(t *testing.T) {
			lws := wrappers.BuildLeaderWorkerSet("default").Replica(1).Size(1).
				RestartPolicy(leaderworkerset.RecreateGroupOnPodRestart).MaxGroupRestarts(2).Obj()
			leader := podCtrlRestartedLeader(lws, 5*time.Minute)
			leader.UID = "failed-leader"
			cli := fake.NewClientBuilder().WithScheme(restartBudgetTestScheme(t)).WithObjects(lws, leader).WithInterceptorFuncs(interceptor.Funcs{
				Delete: func(context.Context, client.WithWatch, client.Object, ...client.DeleteOption) error {
					return tc.deleteErr
				},
			}).Build()
			r := &PodReconciler{Client: cli, apiReader: cli, Record: fakeEventRecorder{}}
			if deleted, result, err := r.handleRestartPolicy(t.Context(), *leader, *lws); err != nil || !deleted || result.RequeueAfter != 0 {
				t.Fatalf("handleRestartPolicy() = (%t, %+v, %v), want clean stop", deleted, result, err)
			}
			assertRestartBudgetState(t, mustGet(t, cli, client.ObjectKeyFromObject(lws), &leaderworkerset.LeaderWorkerSet{}),
				map[string]int32{"revision-a/0": 1}, map[string]types.UID{"revision-a/0": leader.UID})
		})
	}
}

func TestRestartBudgetPrunesChargedLeadersWithCounts(t *testing.T) {
	for _, action := range []string{"recovery", "revision", "scale-down", "surge", "hash handoff", "hash scale-down", "last entry"} {
		t.Run(action, func(t *testing.T) {
			scheme := restartBudgetTestScheme(t)
			lws := wrappers.BuildLeaderWorkerSet("default").Replica(1).Obj()
			lws.Annotations = map[string]string{
				leaderworkerset.GroupRestartCountsAnnotationKey:         `{"revision-a/0":1,"revision-a/1":2,"old-revision/0":3}`,
				leaderworkerset.GroupRestartChargedLeadersAnnotationKey: chargedLeaderAnnotation(t, map[string]types.UID{"revision-a/0": "leader-0", "revision-a/1": "leader-1", "old-revision/0": "old-leader"}),
			}
			leader := wrappers.MakePodWithLabels(lws.Name, "0", "0", lws.Namespace, 1)
			leader.Labels[leaderworkerset.RevisionKey] = "revision-a"
			if action == "last entry" {
				lws.Annotations[leaderworkerset.GroupRestartCountsAnnotationKey] = `{"revision-a/0":1}`
				lws.Annotations[leaderworkerset.GroupRestartChargedLeadersAnnotationKey] = chargedLeaderAnnotation(t, map[string]types.UID{"revision-a/0": "leader-0"})
			}
			cli := fake.NewClientBuilder().WithScheme(scheme).WithObjects(lws).Build()
			pods := &PodReconciler{Client: cli}
			sets := &LeaderWorkerSetReconciler{Client: cli}
			var err error
			wantCounts := map[string]int32{}
			wantCharged := map[string]types.UID{}
			switch action {
			case "recovery":
				err = pods.clearGroupRestartCount(t.Context(), lws, leader)
				wantCounts = map[string]int32{"revision-a/1": 2, "old-revision/0": 3}
				wantCharged = map[string]types.UID{"revision-a/1": "leader-1", "old-revision/0": "old-leader"}
			case "revision":
				err = sets.cleanupObsoleteGroupRestartCounts(t.Context(), lws, "revision-a")
				wantCounts = map[string]int32{"revision-a/0": 1, "revision-a/1": 2}
				wantCharged = map[string]types.UID{"revision-a/0": "leader-0", "revision-a/1": "leader-1"}
			case "scale-down":
				err = sets.pruneScaledDownGroupRestartCounts(t.Context(), lws, 1)
				wantCounts = map[string]int32{"revision-a/0": 1, "old-revision/0": 3}
				wantCharged = map[string]types.UID{"revision-a/0": "leader-0", "old-revision/0": "old-leader"}
			case "surge":
				err = sets.pruneScaledDownGroupRestartCounts(t.Context(), lws, 2)
				wantCounts = map[string]int32{"revision-a/0": 1, "revision-a/1": 2, "old-revision/0": 3}
				wantCharged = map[string]types.UID{"revision-a/0": "leader-0", "revision-a/1": "leader-1", "old-revision/0": "old-leader"}
			case "last entry":
				err = pods.clearGroupRestartCount(t.Context(), lws, leader)
			case "hash handoff":
				leader.Labels[leaderworkerset.GroupIndexLabelKey] = "new-group"
				err = pods.claimGroupRestartCountForHashLeader(t.Context(), lws, leader)
				wantCounts = map[string]int32{"revision-a/0": 1, "revision-a/new-group": 2, "old-revision/0": 3}
				wantCharged = map[string]types.UID{"revision-a/0": "leader-0", "old-revision/0": "old-leader"}
			case "hash scale-down":
				err = sets.pruneHashGroupRestartCounts(t.Context(), lws, "revision-a")
				wantCounts = map[string]int32{"revision-a/1": 2, "old-revision/0": 3}
				wantCharged = map[string]types.UID{"revision-a/1": "leader-1", "old-revision/0": "old-leader"}
			}
			if err != nil {
				t.Fatal(err)
			}
			var current leaderworkerset.LeaderWorkerSet
			if err := cli.Get(t.Context(), client.ObjectKeyFromObject(lws), &current); err != nil {
				t.Fatal(err)
			}
			assertRestartBudgetState(t, &current, wantCounts, wantCharged)
			if action == "last entry" {
				for _, key := range []string{leaderworkerset.GroupRestartCountsAnnotationKey, leaderworkerset.GroupRestartChargedLeadersAnnotationKey} {
					if _, found := current.Annotations[key]; found {
						t.Fatalf("empty annotation %s was not removed", key)
					}
				}
			}
		})
	}
}

func assertRestartBudgetState(t *testing.T, lws *leaderworkerset.LeaderWorkerSet, wantCounts map[string]int32, wantCharged map[string]types.UID) {
	t.Helper()
	counts, err := parseGroupRestartCounts(lws.Annotations[leaderworkerset.GroupRestartCountsAnnotationKey])
	if err != nil {
		t.Fatal(err)
	}
	if diff := cmp.Diff(wantCounts, counts); diff != "" {
		t.Fatalf("restart counts mismatch (-want,+got):\n%s", diff)
	}
	// Decode independently of the production parser to verify persisted tokens.
	charged := map[string]string{}
	if raw := lws.Annotations[leaderworkerset.GroupRestartChargedLeadersAnnotationKey]; raw != "" {
		if err := json.Unmarshal([]byte(raw), &charged); err != nil {
			t.Fatal(err)
		}
	}
	wantTokens := map[string]string{}
	for key, uid := range wantCharged {
		wantTokens[key] = chargedLeaderToken(uid)
	}
	if diff := cmp.Diff(wantTokens, charged); diff != "" {
		t.Fatalf("charged leaders mismatch (-want,+got):\n%s", diff)
	}
}
