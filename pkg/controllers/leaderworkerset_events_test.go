/*
Copyright 2026.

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
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	eventsv1 "k8s.io/api/events/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/client-go/tools/events"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	leaderworkerset "sigs.k8s.io/lws/api/leaderworkerset/v1"
	"sigs.k8s.io/lws/pkg/schedulerprovider"
	revisionutils "sigs.k8s.io/lws/pkg/utils/revision"
	"sigs.k8s.io/lws/test/wrappers"
)

// TestSchedulingFailureEventKeepsPercentInErrorText asserts that a scheduling
// error carrying a percent sign is recorded verbatim. The error text is
// arbitrary, so passing it as the event's format string lets fmt read any verb
// in it as a directive and the event records garbled text.
func TestSchedulingFailureEventKeepsPercentInErrorText(t *testing.T) {
	ctx := context.Background()
	reconcileErr := errors.New("failed to create workload: quota 100% exceeded")

	lws := wrappers.BuildLeaderWorkerSet("default").Obj()
	r, _, recorder := lwsSchedNewReconciler(t, interceptor.Funcs{}, lws)

	if err := r.failWorkloadScheduling(ctx, lws, schedulerprovider.ReasonWorkloadCreateFailed, reconcileErr); !errors.Is(err, reconcileErr) {
		t.Fatalf("failWorkloadScheduling() = %v, want it to wrap %v", err, reconcileErr)
	}

	want := []string{
		corev1.EventTypeWarning + " " + schedulerprovider.ReasonWorkloadCreateFailed + " " + reconcileErr.Error(),
	}
	if diff := cmp.Diff(want, podCtrlDrainEvents(recorder)); diff != "" {
		t.Errorf("unexpected events (-want +got):\n%s", diff)
	}
}

// TestConditionEventKeepsPercentInMessage asserts that a condition message
// carrying a percent sign is recorded verbatim, with the suffix appended.
func TestConditionEventKeepsPercentInMessage(t *testing.T) {
	lws := wrappers.BuildLeaderWorkerSet("default").Obj()
	r, _, recorder := lwsSchedNewReconciler(t, interceptor.Funcs{}, lws)

	conditions := []metav1.Condition{{
		Type:    string(leaderworkerset.LeaderWorkerSetConditionType("Ready")),
		Status:  metav1.ConditionFalse,
		Reason:  "QuotaExceeded",
		Message: "quota 100% exceeded",
	}}
	r.recordConditionEvents(lws, nil, conditions, false, " (retried)")

	want := []string{corev1.EventTypeNormal + " QuotaExceeded quota 100% exceeded (retried)"}
	if diff := cmp.Diff(want, podCtrlDrainEvents(recorder)); diff != "" {
		t.Errorf("unexpected events (-want +got):\n%s", diff)
	}
}

// TestGroupsUpdatingEventReportsUpdateAction asserts that lowering the leader
// StatefulSet partition records GroupsUpdating with the Update action. The
// action is a short machine-readable verb that event consumers filter and
// aggregate on, so it must not carry the human-readable note.
func TestGroupsUpdatingEventReportsUpdateAction(t *testing.T) {
	ctx := context.Background()
	lws := wrappers.BuildBasicLeaderWorkerSet("test-sample", "default").
		Replica(3).
		Size(2).
		RolloutStrategy(leaderworkerset.RolloutStrategy{
			Type: leaderworkerset.RollingUpdateStrategyType,
			RollingUpdateConfiguration: &leaderworkerset.RollingUpdateConfiguration{
				Partition:      ptr.To[int32](0),
				MaxUnavailable: intstr.FromInt32(1),
				MaxSurge:       intstr.FromInt32(0),
			},
		}).Obj()
	lws.UID = "lws-uid"

	// The leader StatefulSet already carries the target revision, so the LWS
	// itself is not updated in this pass and the rollout only advances the
	// partition over the groups that still run the old revision.
	sts := &appsv1.StatefulSet{
		ObjectMeta: metav1.ObjectMeta{
			Name:       lws.Name,
			Namespace:  lws.Namespace,
			UID:        "leader-sts-uid",
			Generation: 2,
			Labels: map[string]string{
				leaderworkerset.SetNameLabelKey: lws.Name,
				leaderworkerset.RevisionKey:     "rev-2",
				leaderworkerset.RoleLabelKey:    leaderworkerset.RoleLeader,
			},
			Annotations: map[string]string{
				leaderworkerset.ReplicasAnnotationKey: "3",
			},
		},
		Spec: appsv1.StatefulSetSpec{
			Replicas: ptr.To[int32](3),
			UpdateStrategy: appsv1.StatefulSetUpdateStrategy{
				Type:          appsv1.RollingUpdateStatefulSetStrategyType,
				RollingUpdate: &appsv1.RollingUpdateStatefulSetStrategy{Partition: ptr.To[int32](3)},
			},
		},
		Status: appsv1.StatefulSetStatus{
			ObservedGeneration: 2,
			Replicas:           3,
			CurrentRevision:    "sts-rev-1",
			UpdateRevision:     "sts-rev-2",
		},
	}

	objs := []client.Object{lws, sts}
	// Every group is whole-group Ready on the old revision, so the rollout can
	// take its first step and lower the partition from 3 to 2.
	for ord := 0; ord < 3; ord++ {
		objs = append(objs, makeOwnedGroupObjects(lws, sts, ord, 2, "rev-1", "sts-rev-1", true, true, true)...)
	}

	c, r := newCombinedTestClient(t, objs...)
	rev2CR, err := revisionutils.NewRevision(ctx, c, lws, "rev-2")
	if err != nil {
		t.Fatalf("NewRevision() error = %v", err)
	}
	if _, err := revisionutils.CreateRevision(ctx, c, rev2CR); err != nil {
		t.Fatalf("CreateRevision() error = %v", err)
	}

	// Only a verbose FakeRecorder keeps the action in the recorded string.
	recorder := r.Record.(*events.FakeRecorder)
	recorder.Verbose = true

	req := reconcile.Request{NamespacedName: client.ObjectKeyFromObject(lws)}
	if _, err := r.Reconcile(ctx, req); err != nil {
		t.Fatalf("Reconcile() error = %v", err)
	}

	var updatedSts appsv1.StatefulSet
	if err := c.Get(ctx, req.NamespacedName, &updatedSts); err != nil {
		t.Fatalf("reading sts: %v", err)
	}
	if got := *updatedSts.Spec.UpdateStrategy.RollingUpdate.Partition; got != 2 {
		t.Fatalf("partition = %d, want 2 so that the rollout emits a GroupsUpdating event", got)
	}

	want := strings.Join([]string{"Normal", GroupsUpdating, Update, "Updating replica 2"}, " ")
	var got []string
	for len(recorder.Events) > 0 {
		ev := <-recorder.Events
		got = append(got, ev)
		if strings.Contains(ev, want) {
			return
		}
	}
	t.Fatalf("no event containing %q, got %v", want, got)
}

type recordingEventSink struct {
	mu      sync.Mutex
	created []*eventsv1.Event
	patched int
	notify  chan struct{}
}

func (s *recordingEventSink) Create(_ context.Context, event *eventsv1.Event) (*eventsv1.Event, error) {
	s.mu.Lock()
	s.created = append(s.created, event.DeepCopy())
	s.mu.Unlock()
	select {
	case s.notify <- struct{}{}:
	default:
	}
	return event, nil
}

func (s *recordingEventSink) Update(_ context.Context, event *eventsv1.Event) (*eventsv1.Event, error) {
	return event, nil
}

func (s *recordingEventSink) Patch(_ context.Context, oldEvent *eventsv1.Event, _ []byte) (*eventsv1.Event, error) {
	s.mu.Lock()
	s.patched++
	s.mu.Unlock()
	select {
	case s.notify <- struct{}{}:
	default:
	}
	return oldEvent, nil
}

// TestGroupsUpdatingConsecutivePartitionDropsAreNotDeduplicated verifies that
// consecutive leader StatefulSet partition drops emit distinct eventsv1.Event
// objects through the real client-go EventBroadcaster even when the parent
// LeaderWorkerSet ResourceVersion does not change between reconciles.
func TestGroupsUpdatingConsecutivePartitionDropsAreNotDeduplicated(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	lws := wrappers.BuildBasicLeaderWorkerSet("test-sample", "default").
		Replica(4).
		Size(2).
		RolloutStrategy(leaderworkerset.RolloutStrategy{
			Type: leaderworkerset.RollingUpdateStrategyType,
			RollingUpdateConfiguration: &leaderworkerset.RollingUpdateConfiguration{
				Partition:      ptr.To[int32](0),
				MaxUnavailable: intstr.FromInt32(1),
				MaxSurge:       intstr.FromInt32(0),
			},
		}).Obj()
	lws.UID = "lws-uid"

	sts := &appsv1.StatefulSet{
		ObjectMeta: metav1.ObjectMeta{
			Name:       lws.Name,
			Namespace:  lws.Namespace,
			UID:        "leader-sts-uid",
			Generation: 2,
			Labels: map[string]string{
				leaderworkerset.SetNameLabelKey: lws.Name,
				leaderworkerset.RevisionKey:     "rev-2",
				leaderworkerset.RoleLabelKey:    leaderworkerset.RoleLeader,
			},
			Annotations: map[string]string{
				leaderworkerset.ReplicasAnnotationKey: "4",
			},
		},
		Spec: appsv1.StatefulSetSpec{
			Replicas: ptr.To[int32](4),
			UpdateStrategy: appsv1.StatefulSetUpdateStrategy{
				Type:          appsv1.RollingUpdateStatefulSetStrategyType,
				RollingUpdate: &appsv1.RollingUpdateStatefulSetStrategy{Partition: ptr.To[int32](4)},
			},
		},
		Status: appsv1.StatefulSetStatus{
			ObservedGeneration: 2,
			Replicas:           4,
			CurrentRevision:    "sts-rev-1",
			UpdateRevision:     "sts-rev-2",
		},
	}

	objs := []client.Object{lws, sts}
	for ord := 0; ord < 4; ord++ {
		objs = append(objs, makeOwnedGroupObjects(lws, sts, ord, 2, "rev-1", "sts-rev-1", true, true, true)...)
	}

	c, r := newCombinedTestClient(t, objs...)
	rev2CR, err := revisionutils.NewRevision(ctx, c, lws, "rev-2")
	if err != nil {
		t.Fatalf("NewRevision() error = %v", err)
	}
	if _, err := revisionutils.CreateRevision(ctx, c, rev2CR); err != nil {
		t.Fatalf("CreateRevision() error = %v", err)
	}

	// Run a first reconcile (4 -> 3) with the real broadcaster after seeding
	// status so the first drop does not mutate LWS status, leaving LWS
	// ResourceVersion unchanged across consecutive partition drops (4 -> 3 and
	// 3 -> 2), matching the envtest race where SetPodGroupToReady finishes before
	// an intermediate status write.
	req := reconcile.Request{NamespacedName: client.ObjectKeyFromObject(lws)}
	if _, err := r.Reconcile(ctx, req); err != nil {
		t.Fatalf("priming Reconcile() error = %v", err)
	}
	// Reset leader StatefulSet partition back to 4 while keeping LWS status and
	// ResourceVersion intact so the next reconcile performs 4 -> 3 as a status no-op.
	var primedSts appsv1.StatefulSet
	if err := c.Get(ctx, req.NamespacedName, &primedSts); err != nil {
		t.Fatalf("getting primed sts: %v", err)
	}
	primedSts.Spec.UpdateStrategy.RollingUpdate.Partition = ptr.To[int32](4)
	if err := c.Update(ctx, &primedSts); err != nil {
		t.Fatalf("resetting primed sts partition: %v", err)
	}

	var beforeFirst leaderworkerset.LeaderWorkerSet
	if err := c.Get(ctx, req.NamespacedName, &beforeFirst); err != nil {
		t.Fatalf("getting LWS before first drop: %v", err)
	}

	sink := &recordingEventSink{notify: make(chan struct{}, 16)}
	broadcaster := events.NewBroadcaster(sink)
	if err := broadcaster.StartRecordingToSinkWithContext(ctx); err != nil {
		t.Fatalf("StartRecordingToSinkWithContext() error = %v", err)
	}
	defer broadcaster.Shutdown()
	r.Record = broadcaster.NewRecorder(r.Scheme, "leaderworkerset-controller")

	if _, err := r.Reconcile(ctx, req); err != nil {
		t.Fatalf("first Reconcile() error = %v", err)
	}

	var afterFirst leaderworkerset.LeaderWorkerSet
	if err := c.Get(ctx, req.NamespacedName, &afterFirst); err != nil {
		t.Fatalf("getting LWS after first drop: %v", err)
	}
	if afterFirst.ResourceVersion != beforeFirst.ResourceVersion {
		t.Fatalf("LWS ResourceVersion changed from %s to %s; test requires unchanged RV", beforeFirst.ResourceVersion, afterFirst.ResourceVersion)
	}

	// Simulate ordinal 3 finishing its update on rev-2 while LWS itself is untouched.
	for _, obj := range makeOwnedGroupObjects(&afterFirst, &primedSts, 3, 2, "rev-2", "sts-rev-2", true, true, true) {
		key := client.ObjectKeyFromObject(obj)
		existing := obj.DeepCopyObject().(client.Object)
		if err := c.Get(ctx, key, existing); err != nil {
			t.Fatalf("getting %s: %v", key.Name, err)
		}
		statusCopy := obj.DeepCopyObject().(client.Object)
		obj.SetResourceVersion(existing.GetResourceVersion())
		if err := c.Update(ctx, obj); err != nil {
			t.Fatalf("updating %s: %v", key.Name, err)
		}
		statusCopy.SetResourceVersion(obj.GetResourceVersion())
		if err := c.Status().Update(ctx, statusCopy); err != nil {
			t.Fatalf("updating status of %s: %v", key.Name, err)
		}
	}

	// Second reconcile drops partition 3 -> 2 while LWS starts with the same
	// ResourceVersion that was recorded on the first GroupsUpdating event.
	if _, err := r.Reconcile(ctx, req); err != nil {
		t.Fatalf("second Reconcile() error = %v", err)
	}

	var afterSecondSts appsv1.StatefulSet
	if err := c.Get(ctx, req.NamespacedName, &afterSecondSts); err != nil {
		t.Fatalf("getting sts after second drop: %v", err)
	}
	if got := *afterSecondSts.Spec.UpdateStrategy.RollingUpdate.Partition; got != 2 {
		t.Fatalf("partition after second reconcile = %d, want 2", got)
	}

	// Wait until the broadcaster processes the second GroupsUpdating event.
	hasNote := func(note string) bool {
		for _, ev := range sink.created {
			if ev.Reason == GroupsUpdating && ev.Action == Update && ev.Note == note {
				return true
			}
		}
		return false
	}
	deadline := time.NewTimer(2 * time.Second)
	defer deadline.Stop()
	for {
		sink.mu.Lock()
		got3 := hasNote("Updating replica 3")
		got2 := hasNote("Updating replica 2")
		patched := sink.patched
		var notes []string
		for _, ev := range sink.created {
			if ev.Reason == GroupsUpdating {
				notes = append(notes, ev.Note)
			}
		}
		sink.mu.Unlock()
		if got3 && got2 {
			return
		}
		if got3 && patched > 0 {
			t.Fatalf("second GroupsUpdating event was collapsed into an EventSeries (patched=%d, created=%v)", patched, notes)
		}
		select {
		case <-sink.notify:
		case <-deadline.C:
			t.Fatalf("timed out waiting for distinct GroupsUpdating events; created=%v patched=%d", notes, patched)
		}
	}
}
