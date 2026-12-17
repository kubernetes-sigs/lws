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

package controllers

import (
	"context"
	"fmt"
	"path/filepath"
	"runtime"
	"testing"

	. "github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
	. "github.com/onsi/gomega"

	schedulingv1alpha3 "k8s.io/api/scheduling/v1alpha3"
	schedulingv1beta1 "k8s.io/api/scheduling/v1beta1"
	utilfeature "k8s.io/apiserver/pkg/util/feature"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	volcanov1beta1 "volcano.sh/apis/pkg/apis/scheduling/v1beta1"

	disaggregatedsetv1 "sigs.k8s.io/lws/api/disaggregatedset/v1"
	leaderworkerset "sigs.k8s.io/lws/api/leaderworkerset/v1"
	"sigs.k8s.io/lws/pkg/computedomain"
	"sigs.k8s.io/lws/pkg/controllers"
	disaggregatedsetcontroller "sigs.k8s.io/lws/pkg/controllers/disaggregatedset"
	"sigs.k8s.io/lws/pkg/features"
	"sigs.k8s.io/lws/pkg/schedulerprovider"
	//+kubebuilder:scaffold:imports
)

// These tests use Ginkgo (BDD-style Go testing framework). Refer to
// http://onsi.github.io/ginkgo/ to learn more about Ginkgo.

var (
	cfg        *rest.Config
	k8sClient  client.Client
	k8sManager ctrl.Manager
	testEnv    *envtest.Environment
	// These global context vars used to pass ctx cancel func to AfterSuite as
	// a workaround for https://github.com/kubernetes-sigs/controller-runtime/issues/1571
	ctx           context.Context
	cancel        context.CancelFunc
	podController *controllers.PodReconciler
)

func TestControllers(t *testing.T) {
	RegisterFailHandler(Fail)

	RunSpecs(t, "Controller Suite")
}

var _ = BeforeSuite(func() {
	logf.SetLogger(zap.New(zap.WriteTo(GinkgoWriter), zap.UseDevMode(true)))
	ctx, cancel = context.WithCancel(context.Background())

	By("bootstrapping test environment")
	testEnv = &envtest.Environment{
		ControlPlane: envtest.ControlPlane{
			APIServer: &envtest.APIServer{Args: []string{
				"--feature-gates=GenericWorkload=true,TopologyAwareWorkloadScheduling=true,CompositePodGroup=true",
				"--runtime-config=scheduling.k8s.io/v1beta1=true,scheduling.k8s.io/v1alpha3=true",
			}},
		},
		CRDDirectoryPaths: []string{
			filepath.Join("..", "..", "..", "config", "crd", "bases"),
			filepath.Join("..", "..", "..", "test", "integration", "crd"),
		},
		ErrorIfCRDPathMissing: true,

		// The BinaryAssetsDirectory is only required if you want to run the tests directly
		// without call the makefile target test. If not informed it will look for the
		// default path defined in controller-runtime which is /usr/local/kubebuilder/.
		// Note that you must have the required binaries setup under the bin directory to perform
		// the tests directly. When we run make test it will be setup and used automatically.
		BinaryAssetsDirectory: filepath.Join("..", "..", "..", "bin", "k8s",
			fmt.Sprintf("1.37.0-%s-%s", runtime.GOOS, runtime.GOARCH)),
	}

	var err error
	// cfg is defined in this file globally.
	cfg, err = testEnv.Start()
	Expect(err).NotTo(HaveOccurred())
	Expect(cfg).NotTo(BeNil())

	err = leaderworkerset.AddToScheme(scheme.Scheme)
	Expect(err).NotTo(HaveOccurred())
	err = disaggregatedsetv1.AddToScheme(scheme.Scheme)
	Expect(err).NotTo(HaveOccurred())
	err = computedomain.AddToScheme(scheme.Scheme)
	Expect(err).NotTo(HaveOccurred())

	err = volcanov1beta1.AddToScheme(scheme.Scheme)
	gomega.Expect(err).NotTo(gomega.HaveOccurred())
	err = schedulingv1beta1.AddToScheme(scheme.Scheme)
	gomega.Expect(err).NotTo(gomega.HaveOccurred())
	err = schedulingv1alpha3.AddToScheme(scheme.Scheme)
	gomega.Expect(err).NotTo(gomega.HaveOccurred())

	//+kubebuilder:scaffold:scheme

	k8sClient, err = client.New(cfg, client.Options{Scheme: scheme.Scheme})
	Expect(err).NotTo(HaveOccurred())
	Expect(k8sClient).NotTo(BeNil())
	mgrOpts := ctrl.Options{
		Scheme: scheme.Scheme,
	}
	Expect(controllers.ConfigureCacheOptions(&mgrOpts.Cache)).To(Succeed())
	k8sManager, err = ctrl.NewManager(cfg, mgrOpts)
	Expect(err).ToNot(HaveOccurred())

	// Register AutoComputeDomain watches and field index in the shared manager,
	// then restore the default (false) so existing suites run with the gate off
	// while AutoComputeDomain specs flip it on via SetFeatureGateDuringTest.
	Expect(utilfeature.DefaultMutableFeatureGate.SetFromMap(map[string]bool{
		string(features.AutoComputeDomain): true,
	})).To(Succeed())

	kubernetesProvider := schedulerprovider.NewKubernetesProvider(k8sManager.GetClient()).WithAPIReader(k8sManager.GetAPIReader())
	lwsController := controllers.NewLeaderWorkerSetReconciler(k8sManager.GetClient(), k8sManager.GetScheme(), k8sManager.GetEventRecorder("leaderworkerset"), kubernetesProvider)

	err = controllers.SetupIndexes(k8sManager.GetFieldIndexer())
	Expect(err).ToNot(HaveOccurred())
	err = schedulerprovider.SetupKubernetesIndexes(k8sManager.GetFieldIndexer())
	Expect(err).ToNot(HaveOccurred())
	err = computedomain.SetupIndexes(k8sManager.GetFieldIndexer())
	Expect(err).ToNot(HaveOccurred())
	err = lwsController.SetupWithManager(k8sManager)
	Expect(err).ToNot(HaveOccurred())

	dsController := disaggregatedsetcontroller.NewDisaggregatedSetReconciler(k8sManager.GetClient(), k8sManager.GetScheme(), k8sManager.GetEventRecorder("disaggregatedset"))
	err = dsController.SetupWithManager(k8sManager)
	Expect(err).ToNot(HaveOccurred())

	err = computedomain.NewReconciler(k8sManager.GetClient()).SetupWithManager(k8sManager)
	Expect(err).ToNot(HaveOccurred())

	podController = controllers.NewPodReconciler(k8sManager.GetClient(), k8sManager.GetScheme(), k8sManager.GetEventRecorder("pod"), kubernetesProvider)
	err = podController.SetupWithManager(k8sManager)
	Expect(err).ToNot(HaveOccurred())

	Expect(utilfeature.DefaultMutableFeatureGate.SetFromMap(map[string]bool{
		string(features.AutoComputeDomain): false,
	})).To(Succeed())

	go func() {
		defer GinkgoRecover()
		err = k8sManager.Start(ctx)
		Expect(err).ToNot(HaveOccurred(), "failed to run manager")
	}()
})

var _ = AfterSuite(func() {
	cancel()
	By("tearing down the test environment")
	err := testEnv.Stop()
	Expect(err).NotTo(HaveOccurred())
})
