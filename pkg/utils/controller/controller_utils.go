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

package controller

import (
	"context"
	"fmt"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	coreapplyv1 "k8s.io/client-go/applyconfigurations/core/v1"
	metaapplyv1 "k8s.io/client-go/applyconfigurations/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	leaderworkerset "sigs.k8s.io/lws/api/leaderworkerset/v1"
)

// CreateHeadlessServiceIfNotExists only reuses a non-terminating Service controlled by owner.
// Errors keep callers retrying until stale or terminating Services have been removed.
func CreateHeadlessServiceIfNotExists(ctx context.Context, k8sClient client.Client, Scheme *runtime.Scheme, lws *leaderworkerset.LeaderWorkerSet, serviceName string, serviceSelector map[string]string, owner metav1.Object) error {
	log := ctrl.LoggerFrom(ctx)
	// If the headless service does not exist in the namespace, create it.
	var headlessService corev1.Service
	if err := k8sClient.Get(ctx, types.NamespacedName{Name: serviceName, Namespace: lws.Namespace}, &headlessService); err != nil {
		if client.IgnoreNotFound(err) != nil {
			return err
		}
		headlessService := corev1.Service{
			ObjectMeta: metav1.ObjectMeta{
				Name:      serviceName,
				Namespace: lws.Namespace,
				Labels:    map[string]string{leaderworkerset.SetNameLabelKey: lws.Name},
			},
			Spec: corev1.ServiceSpec{
				ClusterIP:                "None", // defines service as headless
				Selector:                 serviceSelector,
				PublishNotReadyAddresses: true,
			},
		}

		// Set the controller owner reference for garbage collection and reconciliation.
		if err := ctrl.SetControllerReference(owner, &headlessService, Scheme); err != nil {
			return err
		}
		// create the service in the cluster
		log.V(2).Info("Creating headless service.")
		if err := k8sClient.Create(ctx, &headlessService); err != nil {
			return err
		}
	} else if headlessService.DeletionTimestamp != nil {
		return fmt.Errorf("waiting for headless service %s/%s to finish deletion", headlessService.Namespace, serviceName)
	} else if !metav1.IsControlledBy(&headlessService, owner) {
		return fmt.Errorf("headless service %s/%s has controller owner %+v; expected %s with UID %s", headlessService.Namespace, serviceName, metav1.GetControllerOf(&headlessService), owner.GetName(), owner.GetUID())
	}
	return nil
}

// GetPVCApplyConfiguration returns the claim templates the controller applies
// to the leader and worker StatefulSets, copied from the LeaderWorkerSet.
func GetPVCApplyConfiguration(lws *leaderworkerset.LeaderWorkerSet) []*coreapplyv1.PersistentVolumeClaimApplyConfiguration {
	if lws == nil {
		return []*coreapplyv1.PersistentVolumeClaimApplyConfiguration{}
	}
	return pvcApplyConfigurations(lws.Namespace, lws.Spec.LeaderWorkerTemplate.VolumeClaimTemplates)
}

func pvcApplyConfigurations(namespace string, templates []corev1.PersistentVolumeClaim) []*coreapplyv1.PersistentVolumeClaimApplyConfiguration {
	pvcApplyConfiguration := []*coreapplyv1.PersistentVolumeClaimApplyConfiguration{}
	for _, pvc := range templates {
		pvcSpecApplyConfig := coreapplyv1.PersistentVolumeClaimSpec().WithAccessModes(pvc.Spec.AccessModes...)
		if pvc.Spec.StorageClassName != nil {
			pvcSpecApplyConfig = pvcSpecApplyConfig.WithStorageClassName(*pvc.Spec.StorageClassName)
		}
		if pvc.Spec.VolumeMode != nil {
			pvcSpecApplyConfig = pvcSpecApplyConfig.WithVolumeMode(*pvc.Spec.VolumeMode)
		}
		if len(pvc.Spec.Resources.Requests) > 0 || len(pvc.Spec.Resources.Limits) > 0 {
			vrrApplyConfig := coreapplyv1.VolumeResourceRequirementsApplyConfiguration{}
			if len(pvc.Spec.Resources.Requests) > 0 {
				vrrApplyConfig.Requests = &pvc.Spec.Resources.Requests
			}
			if len(pvc.Spec.Resources.Limits) > 0 {
				vrrApplyConfig.Limits = &pvc.Spec.Resources.Limits
			}
			pvcSpecApplyConfig = pvcSpecApplyConfig.WithResources(&vrrApplyConfig)
		}
		if selector := labelSelectorApplyConfiguration(pvc.Spec.Selector); selector != nil {
			pvcSpecApplyConfig = pvcSpecApplyConfig.WithSelector(selector)
		}
		if ds := pvc.Spec.DataSource; ds != nil {
			dataSource := coreapplyv1.TypedLocalObjectReference().WithKind(ds.Kind).WithName(ds.Name)
			if ds.APIGroup != nil {
				dataSource = dataSource.WithAPIGroup(*ds.APIGroup)
			}
			pvcSpecApplyConfig = pvcSpecApplyConfig.WithDataSource(dataSource)
		}
		if ref := pvc.Spec.DataSourceRef; ref != nil {
			dataSourceRef := coreapplyv1.TypedObjectReference().WithKind(ref.Kind).WithName(ref.Name)
			if ref.APIGroup != nil {
				dataSourceRef = dataSourceRef.WithAPIGroup(*ref.APIGroup)
			}
			if ref.Namespace != nil {
				dataSourceRef = dataSourceRef.WithNamespace(*ref.Namespace)
			}
			pvcSpecApplyConfig = pvcSpecApplyConfig.WithDataSourceRef(dataSourceRef)
		}
		if pvc.Spec.VolumeAttributesClassName != nil {
			pvcSpecApplyConfig = pvcSpecApplyConfig.WithVolumeAttributesClassName(*pvc.Spec.VolumeAttributesClassName)
		}
		config := coreapplyv1.PersistentVolumeClaim(pvc.Name, namespace).
			WithSpec(pvcSpecApplyConfig)
		if len(pvc.Labels) > 0 {
			config = config.WithLabels(pvc.Labels)
		}
		if len(pvc.Annotations) > 0 {
			config = config.WithAnnotations(pvc.Annotations)
		}
		pvcApplyConfiguration = append(pvcApplyConfiguration, config)
	}
	return pvcApplyConfiguration
}

// labelSelectorApplyConfiguration keeps an explicitly empty selector: unlike
// an omitted one it blocks dynamic provisioning (the CSI external-provisioner
// rejects any non-nil selector), so the two must not be conflated.
func labelSelectorApplyConfiguration(selector *metav1.LabelSelector) *metaapplyv1.LabelSelectorApplyConfiguration {
	if selector == nil {
		return nil
	}
	config := metaapplyv1.LabelSelector()
	if len(selector.MatchLabels) > 0 {
		config = config.WithMatchLabels(selector.MatchLabels)
	}
	for _, requirement := range selector.MatchExpressions {
		config = config.WithMatchExpressions(metaapplyv1.LabelSelectorRequirement().
			WithKey(requirement.Key).
			WithOperator(requirement.Operator).
			WithValues(requirement.Values...))
	}
	return config
}

// NormalizedPVCApplyConfiguration returns the claim templates the controller
// applies for templates, with the defaults the API server fills in, so that
// writing a default explicitly does not count as a change.
func NormalizedPVCApplyConfiguration(namespace string, templates []corev1.PersistentVolumeClaim) []*coreapplyv1.PersistentVolumeClaimApplyConfiguration {
	configs := pvcApplyConfigurations(namespace, templates)
	for _, cfg := range configs {
		if cfg.Spec != nil && cfg.Spec.VolumeMode == nil {
			cfg.Spec.WithVolumeMode(corev1.PersistentVolumeFilesystem)
		}
	}
	return configs
}

// withoutLateCopiedFields returns configs without the claim fields that
// earlier releases did not copy to the StatefulSets: claim labels and
// annotations, selector, dataSource, dataSourceRef and volumeAttributesClassName.
func withoutLateCopiedFields(configs []*coreapplyv1.PersistentVolumeClaimApplyConfiguration) []*coreapplyv1.PersistentVolumeClaimApplyConfiguration {
	stripped := make([]*coreapplyv1.PersistentVolumeClaimApplyConfiguration, 0, len(configs))
	for _, cfg := range configs {
		c := *cfg
		c.Labels, c.Annotations = nil, nil
		if cfg.Spec != nil {
			spec := *cfg.Spec
			spec.Selector, spec.DataSource, spec.DataSourceRef, spec.VolumeAttributesClassName = nil, nil, nil, nil
			c.Spec = &spec
		}
		stripped = append(stripped, &c)
	}
	return stripped
}

// hasLateCopiedFields reports whether any claim template sets a field that
// earlier releases did not copy to the StatefulSets.
func hasLateCopiedFields(templates []corev1.PersistentVolumeClaim) bool {
	for _, pvc := range templates {
		if len(pvc.Labels) > 0 || len(pvc.Annotations) > 0 ||
			pvc.Spec.Selector != nil || pvc.Spec.DataSource != nil ||
			pvc.Spec.DataSourceRef != nil || pvc.Spec.VolumeAttributesClassName != nil {
			return true
		}
	}
	return false
}

// StatefulSetPVCApplyConfiguration returns the claim templates to apply to an
// existing StatefulSet. volumeClaimTemplates are immutable on a StatefulSet. A
// StatefulSet created by an older release carries the templates without the
// fields that release did not copy, so applying the full templates would fail
// on every reconcile. When the live templates match the LeaderWorkerSet in
// every other field, the live templates are applied unchanged. Otherwise the
// LeaderWorkerSet templates are returned.
func StatefulSetPVCApplyConfiguration(lws *leaderworkerset.LeaderWorkerSet, live *appsv1.StatefulSet) []*coreapplyv1.PersistentVolumeClaimApplyConfiguration {
	desired := GetPVCApplyConfiguration(lws)
	if lws == nil || live == nil ||
		len(live.Spec.VolumeClaimTemplates) != len(lws.Spec.LeaderWorkerTemplate.VolumeClaimTemplates) ||
		!hasLateCopiedFields(lws.Spec.LeaderWorkerTemplate.VolumeClaimTemplates) ||
		hasLateCopiedFields(live.Spec.VolumeClaimTemplates) {
		return desired
	}
	liveTemplates := NormalizedPVCApplyConfiguration(lws.Namespace, live.Spec.VolumeClaimTemplates)
	normalizedDesired := NormalizedPVCApplyConfiguration(lws.Namespace, lws.Spec.LeaderWorkerTemplate.VolumeClaimTemplates)
	if apiequality.Semantic.DeepEqual(withoutLateCopiedFields(normalizedDesired), liveTemplates) {
		return liveTemplates
	}
	return desired
}
