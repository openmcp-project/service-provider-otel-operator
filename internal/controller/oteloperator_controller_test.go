package controller

import (
	"context"
	"slices"
	"testing"
	"time"

	helmv2 "github.com/fluxcd/helm-controller/api/v2"
	fluxmeta "github.com/fluxcd/pkg/apis/meta"
	sourcev1 "github.com/fluxcd/source-controller/api/v1"
	"github.com/openmcp-project/controller-utils/pkg/clusters"
	ctrlerrors "github.com/openmcp-project/controller-utils/pkg/errors"
	"github.com/openmcp-project/opencontrolplane-runtime/pkg/serviceprovider"
	"github.com/openmcp-project/opencontrolplane-runtime/pkg/serviceprovider/clusteraccess"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/meta/testrestmapper"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	k8stypes "k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	apiv1alpha1 "github.com/openmcp-project/service-provider-otel-operator/api/v1alpha1"
	"github.com/openmcp-project/service-provider-otel-operator/pkg/oteloperator/cpresources"
	"github.com/openmcp-project/service-provider-otel-operator/pkg/oteloperator/flux"
	"github.com/openmcp-project/service-provider-otel-operator/pkg/oteloperator/instance"
	"github.com/openmcp-project/service-provider-otel-operator/pkg/oteloperator/resources"
	"github.com/openmcp-project/service-provider-otel-operator/pkg/oteloperator/testutils"
)

const (
	testObjName      = "test"
	testObjNamespace = "default"
	testVersion      = "v0.20.7"
	testVersionNew   = "v0.20.8"
)

// onboardingScheme includes OtelOperator so the fake onboarding client accepts it.
func onboardingScheme() *runtime.Scheme {
	s := runtime.NewScheme()
	_ = apiv1alpha1.AddToScheme(s)
	return s
}

// HideCrdInterceptor simulates absent CRDs by returning NoKindMatchError for listed Kinds.
func HideCrdInterceptor(hiddenCRDs ...string) interceptor.Funcs {
	return interceptor.Funcs{
		List: func(ctx context.Context, cl client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			gvk := list.GetObjectKind().GroupVersionKind()
			if slices.Contains(hiddenCRDs, gvk.Kind) {
				return &meta.NoKindMatchError{GroupKind: gvk.GroupKind()}
			}
			return cl.List(ctx, list, opts...)
		},
	}
}

func cpClientWith(objs ...client.ObjectList) *clusters.Cluster {
	cl := fake.NewClientBuilder().WithLists(objs...).Build()
	return clusters.NewTestClusterFromClient("cp", cl)
}

func cpClientNoCRDs() *clusters.Cluster {
	cl := fake.NewClientBuilder().WithInterceptorFuncs(
		HideCrdInterceptor("OpenTelemetryCollectorList", "InstrumentationList"),
	).Build()
	return clusters.NewTestClusterFromClient("cp", cl)
}

func onboardingClient(objs ...client.Object) *clusters.Cluster {
	mapper := testrestmapper.TestOnlyStaticRESTMapper(onboardingScheme())
	cl := fake.NewClientBuilder().WithRESTMapper(mapper).WithScheme(onboardingScheme()).WithObjects(objs...).Build()
	return clusters.NewTestClusterFromClient("onboarding", cl)
}

func otelCollectorOnCP(ns, name string) client.ObjectList {
	u := unstructured.Unstructured{}
	u.SetGroupVersionKind(schema.GroupVersionKind{
		Group: cpresources.OtelGroup, Version: cpresources.OtelVersion, Kind: "OpenTelemetryCollector",
	})
	u.SetNamespace(ns)
	u.SetName(name)
	return &unstructured.UnstructuredList{Items: []unstructured.Unstructured{u}}
}

func TestDelete_BlockedWhileOtelCRsExist(t *testing.T) {
	obj := &apiv1alpha1.OtelOperator{}
	obj.Name = testObjName
	obj.Namespace = testObjNamespace

	r := &OtelOperatorReconciler{OnboardingCluster: onboardingClient(obj)}

	cp := cpClientWith(otelCollectorOnCP(testObjNamespace, "my-collector"))
	result, err := r.Delete(context.Background(), obj, &apiv1alpha1.ProviderConfig{}, clusteraccess.ClusterContext{
		MCPCluster: cp,
	})

	require.NoError(t, err)
	assert.Greater(t, result.RequeueAfter.Seconds(), float64(0), "must requeue while CRs exist")

	cond := meta.FindStatusCondition(obj.Status.Conditions, serviceprovider.ServiceProviderConditionReady)
	require.NotNil(t, cond)
	assert.Equal(t, "waiting for user resources to be deleted: OpenTelemetryCollector", cond.Message)
	assert.Equal(t, "UserResourcesExist", cond.Reason)
}

func TestDelete_ProceedsWhenNoCRDsInstalled(t *testing.T) {
	obj := &apiv1alpha1.OtelOperator{}
	obj.Name = testObjName
	obj.Namespace = testObjNamespace

	// Provide a stub PlatformCluster so createObjectManager doesn't nil-deref on RESTConfig.
	// The test only cares that the deletion guard (BlockingKinds) doesn't block — errors from
	// createObjectManager are expected and irrelevant here.
	r := &OtelOperatorReconciler{
		OnboardingCluster: onboardingClient(),
		PlatformCluster:   stubCluster(t, "platform"),
	}

	cp := cpClientNoCRDs()
	wl := stubCluster(t, "workload")
	result, _ := r.Delete(context.Background(), obj, &apiv1alpha1.ProviderConfig{}, clusteraccess.ClusterContext{
		MCPCluster:      cp,
		WorkloadCluster: wl,
	})

	// Guard must not block (RequeueAfter == 0). Errors from missing helm/flux config are fine.
	assert.Equal(t, float64(0), result.RequeueAfter.Seconds(), "guard must not block when CRDs are absent")
}

func TestDelete_ProceedsWhenNoOtelCRs(t *testing.T) {
	obj := &apiv1alpha1.OtelOperator{}
	obj.Name = testObjName
	obj.Namespace = testObjNamespace

	r := &OtelOperatorReconciler{
		OnboardingCluster: onboardingClient(),
		PlatformCluster:   stubCluster(t, "platform"),
	}

	cp := cpClientWith() // CRDs present, no CRs
	wl := stubCluster(t, "workload")
	result, _ := r.Delete(context.Background(), obj, &apiv1alpha1.ProviderConfig{}, clusteraccess.ClusterContext{
		MCPCluster:      cp,
		WorkloadCluster: wl,
	})

	assert.Equal(t, float64(0), result.RequeueAfter.Seconds(), "guard must not block when no CRs exist")
}

func TestSelectKubeStackVersion(t *testing.T) {
	versions := []apiv1alpha1.KubeStackVersion{{Version: testVersion}, {Version: testVersionNew}}
	version, err := selectKubeStackVersion(testVersionNew, &apiv1alpha1.ProviderConfig{
		Spec: apiv1alpha1.ProviderConfigSpec{Versions: versions},
	})
	require.NoError(t, err)
	assert.Equal(t, testVersionNew, version.Version)

	_, err = selectKubeStackVersion("v0.158.0", &apiv1alpha1.ProviderConfig{
		Spec: apiv1alpha1.ProviderConfigSpec{Versions: versions},
	})
	require.ErrorIs(t, err, ctrlerrors.ErrInvalidUserInput)
	require.ErrorContains(t, err, "v0.158.0")
}

func TestPrepareInputs_DeleteFallsBackToInstalledVersionWhenRemovedFromProviderConfig(t *testing.T) {
	obj := &apiv1alpha1.OtelOperator{}
	obj.Name = testObjName
	obj.Namespace = testObjNamespace
	obj.Spec.Version = testVersion
	obj.Status.InstalledVersion = &apiv1alpha1.KubeStackVersion{Version: testVersion}

	r := &OtelOperatorReconciler{}
	pc := &apiv1alpha1.ProviderConfig{Spec: apiv1alpha1.ProviderConfigSpec{
		Versions: []apiv1alpha1.KubeStackVersion{{Version: testVersionNew}}, // v0.20.7 no longer offered
	}}

	_, version, err := r.prepareInputs(obj, pc, true)
	require.NoError(t, err, "deletion must not fail just because the version was removed")
	assert.Equal(t, testVersion, version.Version, "must fall back to the recorded installed version")
}

func TestPrepareInputs_DeleteErrorsWithoutRecordedInstalledVersion(t *testing.T) {
	obj := &apiv1alpha1.OtelOperator{}
	obj.Name = testObjName
	obj.Namespace = testObjNamespace
	obj.Spec.Version = testVersion
	// No Status.InstalledVersion recorded, e.g. the instance never got past a failed apply.

	r := &OtelOperatorReconciler{}
	pc := &apiv1alpha1.ProviderConfig{} // version not offered

	_, _, err := r.prepareInputs(obj, pc, true)
	require.ErrorIs(t, err, ctrlerrors.ErrInvalidUserInput, "nothing to fall back to, so this must still error")
}

func TestPrepareInputs_ApplyNeverFallsBackToInstalledVersion(t *testing.T) {
	obj := &apiv1alpha1.OtelOperator{}
	obj.Name = testObjName
	obj.Namespace = testObjNamespace
	obj.Spec.Version = testVersion
	obj.Status.InstalledVersion = &apiv1alpha1.KubeStackVersion{Version: testVersion}

	r := &OtelOperatorReconciler{}
	pc := &apiv1alpha1.ProviderConfig{Spec: apiv1alpha1.ProviderConfigSpec{
		Versions: []apiv1alpha1.KubeStackVersion{{Version: testVersionNew}}, // v0.20.7 no longer offered
	}}

	_, _, err := r.prepareInputs(obj, pc, false)
	require.ErrorIs(t, err, ctrlerrors.ErrInvalidUserInput, "apply must require the version to still be offered")
}

func TestPrepareInputs_DeletePrefersLiveVersionOverStaleStatus(t *testing.T) {
	obj := &apiv1alpha1.OtelOperator{}
	obj.Name = testObjName
	obj.Namespace = testObjNamespace
	obj.Spec.Version = testVersionNew
	// Status still references an older, no-longer-requested version from a previous install.
	obj.Status.InstalledVersion = &apiv1alpha1.KubeStackVersion{Version: testVersion}

	r := &OtelOperatorReconciler{}
	pc := &apiv1alpha1.ProviderConfig{Spec: apiv1alpha1.ProviderConfigSpec{
		Versions: []apiv1alpha1.KubeStackVersion{{Version: testVersionNew}},
	}}

	_, version, err := r.prepareInputs(obj, pc, true)
	require.NoError(t, err)
	assert.Equal(t, testVersionNew, version.Version, "must use the live, requested version when it's still available")
}

func TestCreateOrUpdate_DoesNotPersistInstalledVersionOnApplyFailure(t *testing.T) {
	obj := &apiv1alpha1.OtelOperator{}
	obj.Name = testObjName
	obj.Namespace = testObjNamespace
	obj.Spec.Version = testVersion

	r := &OtelOperatorReconciler{
		OnboardingCluster: onboardingClient(obj),
		PlatformCluster:   stubCluster(t, "platform"),
	}
	pc := &apiv1alpha1.ProviderConfig{Spec: apiv1alpha1.ProviderConfigSpec{
		Versions: []apiv1alpha1.KubeStackVersion{{Version: testVersion}},
	}}

	// Stub clusters don't have the Flux/Helm schemes registered, so mgr.Apply is
	// expected to fail while reconciling the HelmRelease/OCIRepository objects.
	_, err := r.CreateOrUpdate(context.Background(), obj, pc, clusteraccess.ClusterContext{
		MCPCluster:      stubCluster(t, "cp"),
		WorkloadCluster: stubCluster(t, "workload"),
	})

	require.Error(t, err, "expected the apply to fail due to missing schemes")
	assert.Nil(t, obj.Status.InstalledVersion, "a failed apply must not record the version as installed")
}

func TestPendingResourcesMessage(t *testing.T) {
	resources := []apiv1alpha1.ManagedResource{
		{
			Phase:   apiv1alpha1.Ready,
			Message: "Resource is ready",
		},
		{
			Phase:   apiv1alpha1.Pending,
			Message: "install retries exhausted",
		},
	}
	resources[0].Kind = "OCIRepository"
	resources[0].Name = "test-mcp"
	ns := "tenant"
	resources[0].Namespace = &ns
	resources[1].Kind = "HelmRelease"
	resources[1].Name = "test-mcp"
	resources[1].Namespace = &ns

	got := pendingResourcesMessage(resources)
	want := "HelmRelease tenant/test-mcp is Pending: install retries exhausted"
	assert.Equal(t, want, got)
}

// stubCluster returns a cluster with a fake client and no RESTConfig, suitable for tests
// that need to pass a non-nil PlatformCluster to avoid nil-deref without actually talking to it.
func stubCluster(t *testing.T, id string) *clusters.Cluster {
	t.Helper()
	s := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(s)
	cl := fake.NewClientBuilder().WithScheme(s).Build()
	return clusters.NewTestClusterFromClient(id, cl)
}

func TestTokenBinding(t *testing.T) {
	const providerName = "otel-operator"
	providerConfig := func() *apiv1alpha1.ProviderConfig {
		return &apiv1alpha1.ProviderConfig{
			ObjectMeta: metav1.ObjectMeta{Name: providerName},
			Spec: apiv1alpha1.ProviderConfigSpec{
				Versions: []apiv1alpha1.KubeStackVersion{
					{Version: testVersion},
					{Version: testVersionNew, HelmValues: &apiextensionsv1.JSON{Raw: []byte(`{"namespaceOverride": "custom-ns"}`)}},
				},
			},
		}
	}
	otelWithInstanceID := func(version string) *apiv1alpha1.OtelOperator {
		obj := &apiv1alpha1.OtelOperator{ObjectMeta: metav1.ObjectMeta{Name: testObjName, Namespace: testObjNamespace}}
		obj.Spec.Version = version
		instance.SetID(obj, instance.GenerateID(obj))
		return obj
	}
	tests := []struct {
		name          string
		obj           *apiv1alpha1.OtelOperator
		pc            *apiv1alpha1.ProviderConfig
		wantOK        bool
		wantErr       bool
		wantNamespace string
	}{
		{
			name: "no instance ID is not ready",
			obj:  &apiv1alpha1.OtelOperator{ObjectMeta: metav1.ObjectMeta{Name: testObjName, Namespace: testObjNamespace}},
			pc:   providerConfig(),
		},
		{
			name:          "default namespace",
			obj:           otelWithInstanceID(testVersion),
			pc:            providerConfig(),
			wantOK:        true,
			wantNamespace: namespaceOtelOperator,
		},
		{
			name:          "namespace override from the selected version",
			obj:           otelWithInstanceID(testVersionNew),
			pc:            providerConfig(),
			wantOK:        true,
			wantNamespace: "custom-ns",
		},
		{
			name:    "missing provider config returns an error",
			obj:     otelWithInstanceID(testVersion),
			wantErr: true,
		},
		{
			name:    "unknown version returns an error",
			obj:     otelWithInstanceID("v9.9.9"),
			pc:      providerConfig(),
			wantErr: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var objs []client.Object
			if tt.pc != nil {
				objs = append(objs, tt.pc)
			}
			r := &OtelOperatorReconciler{PlatformCluster: testutils.CreateTestClusterWithClient(t, "platform", objs...)}

			binding, ok, err := r.TokenBinding(providerName)(context.Background(), tt.obj)
			if tt.wantErr {
				assert.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.wantOK, ok)
			if !tt.wantOK {
				return
			}
			assert.Equal(t, k8stypes.NamespacedName{Name: "otel-operator-server", Namespace: tt.wantNamespace}, binding.ServiceAccount)
			assert.Equal(t, k8stypes.NamespacedName{Name: "kube-api-access-otel-operator-server", Namespace: instance.Namespace(tt.obj)}, binding.Secret)
		})
	}
}

// fluxCluster returns a cluster with a fake client that knows the Flux types, so mgr.Apply can reconcile them.
func fluxCluster(t *testing.T, id string, objs ...client.Object) *clusters.Cluster {
	t.Helper()
	s := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(s))
	require.NoError(t, sourcev1.AddToScheme(s))
	require.NoError(t, helmv2.AddToScheme(s))
	cl := fake.NewClientBuilder().WithScheme(s).WithObjects(objs...).Build()
	return clusters.NewTestClusterFromClient(id, cl).WithRESTConfig(&rest.Config{
		Host:            "https://" + id + ".example.com",
		TLSClientConfig: rest.TLSClientConfig{CAData: []byte("ca")},
	})
}

func TestCreateOrUpdate_RequeuesWhileProgressing(t *testing.T) {
	obj := &apiv1alpha1.OtelOperator{}
	obj.Name = testObjName
	obj.Namespace = testObjNamespace
	obj.Spec.Version = testVersion

	r := &OtelOperatorReconciler{
		OnboardingCluster: onboardingClient(obj),
		PlatformCluster:   fluxCluster(t, "platform"),
	}
	pc := &apiv1alpha1.ProviderConfig{Spec: apiv1alpha1.ProviderConfigSpec{
		Versions: []apiv1alpha1.KubeStackVersion{{Version: testVersion, ChartURL: new("oci://example.com/chart")}},
	}}

	// Flux hasn't reconciled the new HelmReleases yet, so the managed resources are not ready.
	res, err := r.CreateOrUpdate(context.Background(), obj, pc, clusteraccess.ClusterContext{
		MCPCluster:      fluxCluster(t, "cp"),
		WorkloadCluster: fluxCluster(t, "workload"),
	})
	require.NoError(t, err)
	assert.Equal(t, progressCheckInterval, res.RequeueAfter)
	assert.Equal(t, serviceprovider.StatusPhaseProgressing, obj.Status.Phase)
}

// managedResource returns a ManagedResource of the given kind and phase.
func managedResource(kind string, phase apiv1alpha1.InstancePhase) apiv1alpha1.ManagedResource {
	return apiv1alpha1.ManagedResource{TypedObjectReference: corev1.TypedObjectReference{Kind: kind}, Phase: phase}
}

func TestReadinessResult(t *testing.T) {
	tests := []struct {
		name             string
		resources        []apiv1alpha1.ManagedResource
		working          bool
		wantRequeueAfter time.Duration
		wantPhase        string
		wantReason       string
	}{
		{
			name:      "all ready",
			resources: []apiv1alpha1.ManagedResource{{Phase: apiv1alpha1.Ready}, {Phase: apiv1alpha1.Ready}},
			wantPhase: serviceprovider.StatusPhaseReady,
		},
		{
			name:             "one pending while working requeues fast",
			resources:        []apiv1alpha1.ManagedResource{{Phase: apiv1alpha1.Ready}, {Phase: apiv1alpha1.Pending}},
			working:          true,
			wantRequeueAfter: progressCheckInterval,
			wantPhase:        serviceprovider.StatusPhaseProgressing,
			wantReason:       "Reconciling",
		},
		{
			// The pending resource failed on its current generation without stalling; polling every 10s won't fix it.
			name:             "one pending failed without stalling backs off",
			resources:        []apiv1alpha1.ManagedResource{{Phase: apiv1alpha1.Ready}, {Phase: apiv1alpha1.Pending}},
			working:          false,
			wantRequeueAfter: failedCheckInterval,
			wantPhase:        serviceprovider.StatusPhaseProgressing,
			wantReason:       "Reconciling",
		},
		{
			name:       "one stalled",
			resources:  []apiv1alpha1.ManagedResource{{Phase: apiv1alpha1.Pending}, {Phase: apiv1alpha1.Failed}},
			wantPhase:  serviceprovider.StatusPhaseProgressing,
			wantReason: "Stalled",
		},
		{
			name: "stalled HelmRelease while Flux is busy with the OCIRepository requeues fast",
			resources: []apiv1alpha1.ManagedResource{
				managedResource(ociRepositoryKind, apiv1alpha1.Pending),
				managedResource("HelmRelease", apiv1alpha1.Failed),
			},
			working:          true,
			wantRequeueAfter: progressCheckInterval,
			wantPhase:        serviceprovider.StatusPhaseProgressing,
			wantReason:       "Reconciling",
		},
		{
			// The OCIRepository failed without stalling, so it can still clear the HelmRelease's stall and
			// the object stays Progressing, but Flux isn't busy with anything: back off.
			name: "stalled HelmRelease while the OCIRepository failed without stalling backs off",
			resources: []apiv1alpha1.ManagedResource{
				managedResource(ociRepositoryKind, apiv1alpha1.Pending),
				managedResource("HelmRelease", apiv1alpha1.Failed),
			},
			working:          false,
			wantRequeueAfter: failedCheckInterval,
			wantPhase:        serviceprovider.StatusPhaseProgressing,
			wantReason:       "Reconciling",
		},
		{
			name: "stalled OCIRepository while a HelmRelease is pending doesn't requeue",
			resources: []apiv1alpha1.ManagedResource{
				managedResource(ociRepositoryKind, apiv1alpha1.Failed),
				managedResource("HelmRelease", apiv1alpha1.Pending),
			},
			working:    true,
			wantPhase:  serviceprovider.StatusPhaseProgressing,
			wantReason: "Stalled",
		},
		{
			name: "stalled CRD HelmRelease while the dependent HelmRelease is pending doesn't requeue",
			resources: []apiv1alpha1.ManagedResource{
				managedResource(ociRepositoryKind, apiv1alpha1.Ready),
				managedResource("HelmRelease", apiv1alpha1.Failed),
				managedResource("HelmRelease", apiv1alpha1.Pending),
			},
			working:    true,
			wantPhase:  serviceprovider.StatusPhaseProgressing,
			wantReason: "Stalled",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			obj := &apiv1alpha1.OtelOperator{}
			res := readinessResult(obj, tt.resources, tt.working)
			assert.Equal(t, tt.wantRequeueAfter, res.RequeueAfter)
			assert.Equal(t, tt.wantPhase, obj.Status.Phase)
			if tt.wantReason != "" {
				cond := meta.FindStatusCondition(obj.Status.Conditions, serviceprovider.ServiceProviderConditionReady)
				require.NotNil(t, cond)
				assert.Equal(t, tt.wantReason, cond.Reason)
			}
		})
	}
}

// fluxResult returns a reconcile result for a Flux object with the given conditions, evaluated by flux.Status.
func fluxResult(obj client.Object, conds []metav1.Condition) resources.Result {
	switch o := obj.(type) {
	case *sourcev1.OCIRepository:
		o.Status.Conditions = conds
	case *helmv2.HelmRelease:
		o.Status.Conditions = conds
	}
	return resources.Result{
		Object:  resources.NewManagedObject(obj, resources.ManagedObjectContext{StatusFunc: flux.Status}),
		Cluster: resources.NewManagedCluster(nil, nil, "", resources.ClusterTypePlatform),
	}
}

// TestRequeueFromFluxConditions feeds the condition sets Flux actually leaves on its objects through
// resultsToResources and readinessResult. A failure without stalling keeps Reconciling=True; only Ready tells
// busy (Unknown) from failed (False).
func TestRequeueFromFluxConditions(t *testing.T) {
	// helm-controller after an install failure with retries left.
	hrFailed := []metav1.Condition{
		{Type: fluxmeta.ReadyCondition, Status: metav1.ConditionFalse, Reason: "InstallFailed", Message: "install failed"},
		{Type: fluxmeta.ReconcilingCondition, Status: metav1.ConditionTrue, Reason: fluxmeta.ProgressingWithRetryReason},
	}
	// helm-controller while it runs an upgrade.
	hrBusy := []metav1.Condition{
		{Type: fluxmeta.ReadyCondition, Status: metav1.ConditionUnknown, Reason: fluxmeta.ProgressingReason, Message: "Running 'upgrade' action"},
		{Type: fluxmeta.ReconcilingCondition, Status: metav1.ConditionTrue, Reason: fluxmeta.ProgressingReason},
	}
	// source-controller after a failed fetch of a missing tag, and helm-controller waiting for that source.
	ociFetchFailed := []metav1.Condition{
		{Type: fluxmeta.ReadyCondition, Status: metav1.ConditionFalse, Reason: sourcev1.ReadOperationFailedReason, Message: "tag not found"},
		{Type: sourcev1.FetchFailedCondition, Status: metav1.ConditionTrue, Reason: sourcev1.ReadOperationFailedReason},
		{Type: fluxmeta.ReconcilingCondition, Status: metav1.ConditionTrue, Reason: fluxmeta.ProgressingWithRetryReason},
	}
	hrSourceNotReady := []metav1.Condition{
		{Type: fluxmeta.ReadyCondition, Status: metav1.ConditionFalse, Reason: "SourceNotReady", Message: "source not ready"},
		{Type: fluxmeta.ReconcilingCondition, Status: metav1.ConditionTrue, Reason: fluxmeta.ProgressingReason, Message: "Fulfilling prerequisites"},
	}
	// readyResult is a created object that isn't a Flux object, e.g. the ServiceAccount.
	readyResult := func() resources.Result {
		sa := &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: "sa", UID: "uid"}}
		return resources.Result{
			Object:  resources.NewManagedObject(sa, resources.ManagedObjectContext{StatusFunc: resources.SimpleStatus}),
			Cluster: resources.NewManagedCluster(nil, nil, "", resources.ClusterTypePlatform),
		}
	}
	tests := []struct {
		name             string
		results          []resources.Result
		wantWorking      bool
		wantRequeueAfter time.Duration
	}{
		{
			name:             "HelmRelease failed without stalling backs off",
			results:          []resources.Result{fluxResult(&helmv2.HelmRelease{}, hrFailed), readyResult()},
			wantRequeueAfter: failedCheckInterval,
		},
		{
			// A ready resource after a busy one must not hide that Flux is still busy.
			name:             "busy HelmRelease followed by a ready resource requeues fast",
			results:          []resources.Result{fluxResult(&helmv2.HelmRelease{}, hrBusy), readyResult()},
			wantWorking:      true,
			wantRequeueAfter: progressCheckInterval,
		},
		{
			name:             "busy HelmRelease followed by a failed one requeues fast",
			results:          []resources.Result{fluxResult(&helmv2.HelmRelease{}, hrBusy), fluxResult(&helmv2.HelmRelease{}, hrFailed)},
			wantWorking:      true,
			wantRequeueAfter: progressCheckInterval,
		},
		{
			// A typo'd chart version: the OCIRepository can't fetch the tag and the HelmRelease waits for it.
			name:             "missing chart tag backs off",
			results:          []resources.Result{fluxResult(&sourcev1.OCIRepository{}, ociFetchFailed), fluxResult(&helmv2.HelmRelease{}, hrSourceNotReady)},
			wantRequeueAfter: failedCheckInterval,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			managed, containsError, working := resultsToResources(context.Background(), tt.results)
			assert.False(t, containsError)
			assert.Equal(t, tt.wantWorking, working)
			obj := &apiv1alpha1.OtelOperator{}
			res := readinessResult(obj, managed, working)
			assert.Equal(t, tt.wantRequeueAfter, res.RequeueAfter)
			assert.Equal(t, serviceprovider.StatusPhaseProgressing, obj.Status.Phase)
		})
	}
}
