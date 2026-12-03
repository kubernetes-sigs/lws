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

package computedomain

import (
	"context"
	"errors"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	leaderworkersetv1 "sigs.k8s.io/lws/api/leaderworkerset/v1"
)

// TestEnsureComputeDomainCreateConflict covers the path where the first Get
// finds nothing but another reconcile creates the ComputeDomain before our
// Create: the conflict must be resolved from a fresh Get, adopting only a
// ComputeDomain with the same owner UID.
func TestEnsureComputeDomainCreateConflict(t *testing.T) {
	ctx := context.Background()
	const (
		namespace = "default"
		cdName    = "sample-cd"
	)
	key := types.NamespacedName{Namespace: namespace, Name: cdName}
	labels := map[string]string{
		leaderworkersetv1.SetNameLabelKey: "sample",
		OwnerUIDLabelKey:                  "owner-uid",
	}
	errBoom := errors.New("boom")

	// racingCreate makes Create lose to a concurrent creator: the racer's
	// ComputeDomain is written first and the call returns AlreadyExists.
	racingCreate := func(racerOwner string) func(context.Context, client.WithWatch, client.Object, ...client.CreateOption) error {
		return func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			racer := &ComputeDomain{ObjectMeta: metav1.ObjectMeta{
				Name:      obj.GetName(),
				Namespace: obj.GetNamespace(),
				Labels:    map[string]string{OwnerUIDLabelKey: racerOwner},
			}}
			if err := c.Create(ctx, racer); err != nil {
				return err
			}
			return apierrors.NewAlreadyExists(GroupVersion.WithResource("computedomains").GroupResource(), obj.GetName())
		}
	}

	t.Run("same owner adopts the racing ComputeDomain", func(t *testing.T) {
		c := fake.NewClientBuilder().WithScheme(testScheme(t)).
			WithInterceptorFuncs(interceptor.Funcs{Create: racingCreate("owner-uid")}).Build()
		if err := ensureComputeDomain(ctx, c, namespace, cdName, labels, "LeaderWorkerSet", "sample"); err != nil {
			t.Fatalf("ensureComputeDomain() error = %v, want nil", err)
		}
		got := &ComputeDomain{}
		if err := c.Get(ctx, key, got); err != nil {
			t.Fatalf("get ComputeDomain: %v", err)
		}
		if !controllerutil.ContainsFinalizer(got, leaderworkersetv1.ComputeDomainProtectionFinalizer) {
			t.Errorf("finalizers = %v, want %q", got.Finalizers, leaderworkersetv1.ComputeDomainProtectionFinalizer)
		}
		if !hasLabels(got.Labels, labels) {
			t.Errorf("labels = %v, want to include %v", got.Labels, labels)
		}
	})

	t.Run("other owner is not adopted", func(t *testing.T) {
		c := fake.NewClientBuilder().WithScheme(testScheme(t)).
			WithInterceptorFuncs(interceptor.Funcs{Create: racingCreate("other-uid")}).Build()
		err := ensureComputeDomain(ctx, c, namespace, cdName, labels, "LeaderWorkerSet", "sample")
		if !errors.Is(err, ErrUnexpectedComputeDomainOwner) {
			t.Fatalf("ensureComputeDomain() error = %v, want %v", err, ErrUnexpectedComputeDomainOwner)
		}
		got := &ComputeDomain{}
		if err := c.Get(ctx, key, got); err != nil {
			t.Fatalf("get ComputeDomain: %v", err)
		}
		if len(got.Finalizers) != 0 || got.Labels[OwnerUIDLabelKey] != "other-uid" {
			t.Errorf("foreign ComputeDomain was modified: finalizers = %v, labels = %v", got.Finalizers, got.Labels)
		}
	})

	t.Run("get error after the conflict is returned", func(t *testing.T) {
		gets := 0
		c := fake.NewClientBuilder().WithScheme(testScheme(t)).
			WithInterceptorFuncs(interceptor.Funcs{
				Create: racingCreate("owner-uid"),
				Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					gets++
					if gets > 1 {
						return errBoom
					}
					return c.Get(ctx, key, obj, opts...)
				},
			}).Build()
		if err := ensureComputeDomain(ctx, c, namespace, cdName, labels, "LeaderWorkerSet", "sample"); !errors.Is(err, errBoom) {
			t.Fatalf("ensureComputeDomain() error = %v, want %v", err, errBoom)
		}
	})

	t.Run("create error other than AlreadyExists is returned", func(t *testing.T) {
		c := fake.NewClientBuilder().WithScheme(testScheme(t)).
			WithInterceptorFuncs(interceptor.Funcs{
				Create: func(context.Context, client.WithWatch, client.Object, ...client.CreateOption) error {
					return errBoom
				},
			}).Build()
		if err := ensureComputeDomain(ctx, c, namespace, cdName, labels, "LeaderWorkerSet", "sample"); !errors.Is(err, errBoom) {
			t.Fatalf("ensureComputeDomain() error = %v, want %v", err, errBoom)
		}
	})

	t.Run("get error other than NotFound does not create", func(t *testing.T) {
		creates := 0
		c := fake.NewClientBuilder().WithScheme(testScheme(t)).
			WithInterceptorFuncs(interceptor.Funcs{
				Get: func(context.Context, client.WithWatch, client.ObjectKey, client.Object, ...client.GetOption) error {
					return errBoom
				},
				Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
					creates++
					return c.Create(ctx, obj, opts...)
				},
			}).Build()
		if err := ensureComputeDomain(ctx, c, namespace, cdName, labels, "LeaderWorkerSet", "sample"); !errors.Is(err, errBoom) {
			t.Fatalf("ensureComputeDomain() error = %v, want %v", err, errBoom)
		}
		if creates != 0 {
			t.Errorf("Create was called %d times, want 0", creates)
		}
	})
}
