package flux

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	helmv2 "github.com/fluxcd/helm-controller/api/v2"
	"github.com/fluxcd/pkg/apis/meta"
	sourcev1 "github.com/fluxcd/source-controller/api/v1"
	"github.com/openmcp-project/controller-utils/pkg/clusters"
	"github.com/openmcp-project/opencontrolplane-runtime/pkg/serviceprovider/clusteraccess"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"

	apiv1alpha1 "github.com/openmcp-project/service-provider-otel-operator/api/v1alpha1"
	"github.com/openmcp-project/service-provider-otel-operator/pkg/oteloperator/helm"
	"github.com/openmcp-project/service-provider-otel-operator/pkg/oteloperator/resources"
)

const (
	testTenantNS = "tenant-ns"
	testMCPName  = "test-mcp"
	testOtelNS   = "otel-system"
)

var (
	chartURL = "oci://ghcr.io/example/kube-stack-chart"
)

func TestManageFluxResources_CreatesOneOCIRepositoryAndTwoHelmReleases(t *testing.T) {
	cluster := &fakeManagedCluster{ns: testTenantNS}
	obj := &apiv1alpha1.OtelOperator{
		ObjectMeta: metav1.ObjectMeta{Name: testMCPName, Namespace: "default"},
		Spec:       apiv1alpha1.OtelOperatorSpec{Version: "v0.20.1"},
	}

	ManageFluxResources(ManageFluxResourcesParams{
		Cluster:            cluster,
		CPNamespace:        "opentelemetry-operator-system",
		WorkloadNamespace:  "opentelemetry-operator-system",
		Obj:                obj,
		KubeStackVersion:   apiv1alpha1.KubeStackVersion{Version: "v0.20.1"},
		PollInterval:       time.Minute,
		WorkloadHelmValues: mustWorkloadHelmValues(t),
		CRDHelmValues:      mustCRDHelmValues(t),
		ClusterContext: clusteraccess.ClusterContext{
			MCPAccessSecretKey:      client.ObjectKey{Name: "cp-kubeconfig", Namespace: testTenantNS},
			WorkloadAccessSecretKey: client.ObjectKey{Name: "wl-kubeconfig", Namespace: testTenantNS},
		},
	})

	if len(cluster.objects) != 3 {
		t.Fatalf("expected 3 objects, got %d", len(cluster.objects))
	}

	kubeStackOCIObj := cluster.objects[0].GetObject()
	if _, ok := kubeStackOCIObj.(*sourcev1.OCIRepository); !ok {
		t.Errorf("first object should be kube-stack OCIRepository, got %T", kubeStackOCIObj)
	}
	if kubeStackOCIObj.GetName() != testMCPName {
		t.Errorf("kube-stack OCIRepository name: expected test-mcp, got %s", kubeStackOCIObj.GetName())
	}
	if kubeStackOCIObj.GetNamespace() != testTenantNS {
		t.Errorf("kube-stack OCIRepository namespace: expected tenant-ns, got %s", kubeStackOCIObj.GetNamespace())
	}

	crdHRObj := cluster.objects[1].GetObject()
	if _, ok := crdHRObj.(*helmv2.HelmRelease); !ok {
		t.Errorf("third object should be CRD HelmRelease, got %T", crdHRObj)
	}
	if crdHRObj.GetName() != testMCPName+crdHelmReleaseSuffix {
		t.Errorf("CRD HelmRelease name: expected %s, got %s", testMCPName+crdHelmReleaseSuffix, crdHRObj.GetName())
	}

	workloadHRObj := cluster.objects[2].GetObject()
	if _, ok := workloadHRObj.(*helmv2.HelmRelease); !ok {
		t.Errorf("fourth object should be workload HelmRelease, got %T", workloadHRObj)
	}
	if workloadHRObj.GetName() != testMCPName+workloadHelmReleaseSuffix {
		t.Errorf("workload HelmRelease name: expected %s, got %s", testMCPName+workloadHelmReleaseSuffix, workloadHRObj.GetName())
	}
}

func TestManageFluxResources_ReconcilePopulatesSpec(t *testing.T) {
	cluster := &fakeManagedCluster{ns: testTenantNS}
	obj := &apiv1alpha1.OtelOperator{
		ObjectMeta: metav1.ObjectMeta{Name: testMCPName, Namespace: "default"},
		Spec:       apiv1alpha1.OtelOperatorSpec{Version: "v0.23.1"},
	}

	ManageFluxResources(ManageFluxResourcesParams{
		Cluster:             cluster,
		CPNamespace:         testOtelNS,
		WorkloadNamespace:   testOtelNS,
		ChartPullSecretName: "my-secret",
		Obj:                 obj,
		KubeStackVersion:    apiv1alpha1.KubeStackVersion{Version: "v0.23.1", ChartURL: &chartURL},
		PollInterval:        2 * time.Minute,
		WorkloadHelmValues:  mustWorkloadHelmValues(t),
		CRDHelmValues:       mustCRDHelmValues(t),
		ClusterContext: clusteraccess.ClusterContext{
			MCPAccessSecretKey:      client.ObjectKey{Name: "cp-kubeconfig", Namespace: testTenantNS},
			WorkloadAccessSecretKey: client.ObjectKey{Name: "wl-kubeconfig", Namespace: testTenantNS},
		},
	})

	ociMO := cluster.objects[0]
	if err := ociMO.Reconcile(context.Background()); err != nil {
		t.Fatalf("kube-stack OCIRepository reconcile error: %v", err)
	}
	ociRepo := ociMO.GetObject().(*sourcev1.OCIRepository)
	if ociRepo.Spec.URL != chartURL {
		t.Errorf("kube-stack OCIRepository URL: expected %s, got %s", chartURL, ociRepo.Spec.URL)
	}
	if ociRepo.Spec.Reference == nil || ociRepo.Spec.Reference.Tag != "0.23.1" {
		t.Errorf("kube-stack OCIRepository tag: expected 0.23.1, got %v", ociRepo.Spec.Reference)
	}
	if ociRepo.Spec.SecretRef == nil || ociRepo.Spec.SecretRef.Name != "my-secret" {
		t.Errorf("kube-stack OCIRepository secret ref: expected my-secret, got %v", ociRepo.Spec.SecretRef)
	}

	crdHRMO := cluster.objects[1]
	if err := crdHRMO.Reconcile(context.Background()); err != nil {
		t.Fatalf("CRD HelmRelease reconcile error: %v", err)
	}
	crdHR := crdHRMO.GetObject().(*helmv2.HelmRelease)
	if crdHR.Spec.ReleaseName != testMCPName+crdHelmReleaseSuffix {
		t.Errorf("CRD HelmRelease ReleaseName: expected %s, got %s", testMCPName+crdHelmReleaseSuffix, crdHR.Spec.ReleaseName)
	}
	if crdHR.Spec.KubeConfig == nil || crdHR.Spec.KubeConfig.SecretRef.Name != "cp-kubeconfig" {
		t.Errorf("CRD HelmRelease KubeConfig: expected cp-kubeconfig, got %v", crdHR.Spec.KubeConfig)
	}
	if crdHR.Spec.TargetNamespace != testOtelNS || crdHR.Spec.StorageNamespace != testOtelNS {
		t.Errorf("CRD HelmRelease namespace mismatch: target=%s storage=%s", crdHR.Spec.TargetNamespace, crdHR.Spec.StorageNamespace)
	}
	if crdHR.Spec.ChartRef == nil || crdHR.Spec.ChartRef.Name != testMCPName {
		t.Errorf("CRD HelmRelease ChartRef: expected %s, got %v", testMCPName, crdHR.Spec.ChartRef)
	}
	assertKubeStackCRDValues(t, crdHR.Spec.Values)
	if crdHR.Spec.Install == nil || crdHR.Spec.Install.CRDs != helmv2.Create {
		t.Fatalf("CRD HelmRelease install CRD policy: expected Create, got %#v", crdHR.Spec.Install)
	}
	if crdHR.Spec.Upgrade == nil || crdHR.Spec.Upgrade.CRDs != helmv2.CreateReplace {
		t.Fatalf("CRD HelmRelease upgrade CRD policy: expected CreateReplace, got %#v", crdHR.Spec.Upgrade)
	}
	if len(crdHR.Spec.PostRenderers) != 0 {
		t.Fatalf("CRD HelmRelease should not use post-renderers, got %d", len(crdHR.Spec.PostRenderers))
	}
	if crdHR.Spec.Uninstall == nil || crdHR.Spec.Uninstall.DeletionPropagation == nil || *crdHR.Spec.Uninstall.DeletionPropagation != "orphan" {
		t.Fatalf("CRD HelmRelease should orphan resources on uninstall, got %#v", crdHR.Spec.Uninstall)
	}

	workloadHRMO := cluster.objects[2]
	if err := workloadHRMO.Reconcile(context.Background()); err != nil {
		t.Fatalf("workload HelmRelease reconcile error: %v", err)
	}
	workloadHR := workloadHRMO.GetObject().(*helmv2.HelmRelease)
	if workloadHR.Spec.ReleaseName != testMCPName+workloadHelmReleaseSuffix {
		t.Errorf("workload HelmRelease ReleaseName: expected %s, got %s", testMCPName+workloadHelmReleaseSuffix, workloadHR.Spec.ReleaseName)
	}
	if workloadHR.Spec.TargetNamespace != testOtelNS || workloadHR.Spec.StorageNamespace != testOtelNS {
		t.Errorf("workload HelmRelease namespace mismatch: target=%s storage=%s", workloadHR.Spec.TargetNamespace, workloadHR.Spec.StorageNamespace)
	}
	if workloadHR.Spec.KubeConfig == nil || workloadHR.Spec.KubeConfig.SecretRef.Name != "wl-kubeconfig" {
		t.Errorf("workload HelmRelease KubeConfig: expected wl-kubeconfig, got %v", workloadHR.Spec.KubeConfig)
	}
	if workloadHR.Spec.ChartRef == nil || workloadHR.Spec.ChartRef.Name != testMCPName {
		t.Errorf("workload HelmRelease ChartRef: expected test-mcp, got %v", workloadHR.Spec.ChartRef)
	}
	if len(workloadHR.Spec.PostRenderers) != 0 {
		t.Fatalf("workload HelmRelease should not use post-renderers, got %d", len(workloadHR.Spec.PostRenderers))
	}
	assertKubeStackWorkloadValues(t, workloadHR.Spec.Values)
	if len(workloadHR.Spec.DependsOn) != 1 || workloadHR.Spec.DependsOn[0].Name != testMCPName+crdHelmReleaseSuffix {
		t.Fatalf("workload HelmRelease should depend on CRD HelmRelease, got %#v", workloadHR.Spec.DependsOn)
	}

	deps := workloadHRMO.GetDependencies()
	if len(deps) != 2 {
		t.Fatalf("workload HelmRelease should depend on 2 managed objects, got %d", len(deps))
	}
	if deps[0].GetObject().GetName() != testMCPName || deps[1].GetObject().GetName() != testMCPName+crdHelmReleaseSuffix {
		t.Errorf("workload HelmRelease dependencies should be kube-stack OCIRepository and CRD HelmRelease")
	}
}

func TestFluxStatusUsesFluxConditionMessage(t *testing.T) {
	repo := &sourcev1.OCIRepository{
		Status: sourcev1.OCIRepositoryStatus{
			Conditions: []metav1.Condition{
				{
					Type:    meta.ReadyCondition,
					Status:  metav1.ConditionFalse,
					Reason:  "AuthenticationFailed",
					Message: "failed to login to registry",
				},
			},
		},
	}

	status := Status(repo, apiv1alpha1.PlatformCluster)
	if status.Phase != apiv1alpha1.Pending {
		t.Fatalf("FluxStatus phase = %q, want %q", status.Phase, apiv1alpha1.Pending)
	}
	if status.Message != "failed to login to registry" {
		t.Fatalf("FluxStatus message = %q, want condition message", status.Message)
	}
}

func TestFluxStatusPhases(t *testing.T) {
	tests := []struct {
		name        string
		generation  int64
		conditions  []metav1.Condition
		want        apiv1alpha1.InstancePhase
		wantWorking bool
	}{
		{
			name:        "no conditions",
			want:        apiv1alpha1.Pending,
			wantWorking: true,
		},
		{
			name:       "ready",
			conditions: []metav1.Condition{{Type: meta.ReadyCondition, Status: metav1.ConditionTrue}},
			want:       apiv1alpha1.Ready,
		},
		{
			name:        "ready for an older generation",
			generation:  2,
			conditions:  []metav1.Condition{{Type: meta.ReadyCondition, Status: metav1.ConditionTrue, ObservedGeneration: 1}},
			want:        apiv1alpha1.Pending,
			wantWorking: true,
		},
		{
			name: "stalled",
			conditions: []metav1.Condition{
				{Type: meta.ReadyCondition, Status: metav1.ConditionFalse},
				{Type: meta.StalledCondition, Status: metav1.ConditionTrue},
			},
			want: apiv1alpha1.Failed,
		},
		{
			name:       "stalled for an older generation",
			generation: 2,
			conditions: []metav1.Condition{
				{Type: meta.ReadyCondition, Status: metav1.ConditionFalse, ObservedGeneration: 1},
				{Type: meta.StalledCondition, Status: metav1.ConditionTrue, ObservedGeneration: 1},
			},
			want:        apiv1alpha1.Pending,
			wantWorking: true,
		},
		{
			// helm-controller's end state after a prerequisite failure: it marks Reconciling at the start of
			// the reconcile and doesn't remove it when it fails.
			name: "helm-controller failure keeps reconciling but is not working",
			conditions: []metav1.Condition{
				{Type: meta.ReadyCondition, Status: metav1.ConditionFalse, Reason: "ValuesError", Message: "could not resolve values"},
				{Type: meta.ReconcilingCondition, Status: metav1.ConditionTrue, Reason: meta.ProgressingReason, Message: "Fulfilling prerequisites"},
			},
			want: apiv1alpha1.Pending,
		},
		{
			// source-controller's end state after a failed fetch: Reconciling stays, reason ProgressingWithRetry.
			name: "source-controller fetch failure keeps reconciling but is not working",
			conditions: []metav1.Condition{
				{Type: meta.ReadyCondition, Status: metav1.ConditionFalse, Reason: sourcev1.ReadOperationFailedReason, Message: "tag not found"},
				{Type: sourcev1.FetchFailedCondition, Status: metav1.ConditionTrue, Reason: sourcev1.ReadOperationFailedReason},
				{Type: meta.ReconcilingCondition, Status: metav1.ConditionTrue, Reason: meta.ProgressingWithRetryReason},
			},
			want: apiv1alpha1.Pending,
		},
		{
			// helm-controller after an install failure with retries left.
			name: "install failure with retries left is not working",
			conditions: []metav1.Condition{
				{Type: meta.ReadyCondition, Status: metav1.ConditionFalse, Reason: "InstallFailed", Message: "install failed"},
				{Type: meta.ReconcilingCondition, Status: metav1.ConditionTrue, Reason: meta.ProgressingWithRetryReason},
			},
			want: apiv1alpha1.Pending,
		},
		{
			name: "ready unknown while an action runs is working",
			conditions: []metav1.Condition{
				{Type: meta.ReadyCondition, Status: metav1.ConditionUnknown, Reason: meta.ProgressingReason, Message: "Running 'upgrade' action"},
				{Type: meta.ReconcilingCondition, Status: metav1.ConditionTrue, Reason: meta.ProgressingReason},
			},
			want:        apiv1alpha1.Pending,
			wantWorking: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			hr := &helmv2.HelmRelease{
				ObjectMeta: metav1.ObjectMeta{Generation: tt.generation},
				Status:     helmv2.HelmReleaseStatus{Conditions: tt.conditions},
			}
			status := Status(hr, apiv1alpha1.PlatformCluster)
			if status.Phase != tt.want {
				t.Fatalf("phase = %q, want %q", status.Phase, tt.want)
			}
			if status.Working != tt.wantWorking {
				t.Fatalf("working = %v, want %v", status.Working, tt.wantWorking)
			}
		})
	}
}

func TestHelmReleaseStatus(t *testing.T) {
	const (
		currentRevision = "0.1.0@sha256:current"
		currentDigest   = "sha256:current"
		previousDigest  = "sha256:previous"
	)
	ready := []metav1.Condition{{Type: meta.ReadyCondition, Status: metav1.ConditionTrue}}
	stalled := []metav1.Condition{
		{Type: meta.ReadyCondition, Status: metav1.ConditionFalse},
		{Type: meta.StalledCondition, Status: metav1.ConditionTrue},
	}
	stalledBoom := []metav1.Condition{
		{Type: meta.ReadyCondition, Status: metav1.ConditionFalse, Message: "boom"},
		{Type: meta.StalledCondition, Status: metav1.ConditionTrue},
	}
	// What helm-controller leaves after an install failure with retries left, and while it runs an upgrade.
	// A failure without stalling keeps Reconciling=True; only Ready tells busy (Unknown) from failed (False).
	installFailed := []metav1.Condition{
		{Type: meta.ReadyCondition, Status: metav1.ConditionFalse, Reason: "InstallFailed", Message: "install failed"},
		{Type: meta.ReconcilingCondition, Status: metav1.ConditionTrue, Reason: meta.ProgressingWithRetryReason},
	}
	upgrading := []metav1.Condition{
		{Type: meta.ReadyCondition, Status: metav1.ConditionUnknown, Reason: meta.ProgressingReason, Message: "Running 'upgrade' action"},
		{Type: meta.ReconcilingCondition, Status: metav1.ConditionTrue, Reason: meta.ProgressingReason},
	}
	tests := []struct {
		name        string
		ociRevision string
		conditions  []metav1.Condition
		digest      string
		want        apiv1alpha1.InstancePhase
		wantWorking bool
		wantMessage string
	}{
		{name: "ready for the current chart", ociRevision: currentRevision, conditions: ready, digest: currentDigest, want: apiv1alpha1.Ready},
		{name: "ready for the previous chart", ociRevision: currentRevision, conditions: ready, digest: previousDigest, want: apiv1alpha1.Pending, wantWorking: true},
		{name: "stalled on the current chart", ociRevision: currentRevision, conditions: stalled, digest: currentDigest, want: apiv1alpha1.Failed},
		{name: "stalled on the previous chart", ociRevision: currentRevision, conditions: stalled, digest: previousDigest, want: apiv1alpha1.Pending, wantWorking: true},
		{name: "OCIRepository without artifact keeps the verdict", conditions: stalled, digest: previousDigest, want: apiv1alpha1.Failed},
		{name: "not ready", ociRevision: currentRevision, digest: currentDigest, want: apiv1alpha1.Pending, wantWorking: true},
		{name: "install failed on the current chart", ociRevision: currentRevision, conditions: installFailed, digest: currentDigest, want: apiv1alpha1.Pending, wantMessage: "install failed"},
		{name: "upgrading to the current chart", ociRevision: currentRevision, conditions: upgrading, digest: currentDigest, want: apiv1alpha1.Pending, wantWorking: true},
		{name: "ready for the current chart with a non-semver tag", ociRevision: "latest@sha256:current", conditions: ready, digest: "latest@sha256:current", want: apiv1alpha1.Ready},
		{name: "ready for the previous chart with a non-semver tag", ociRevision: "latest@sha256:current", conditions: ready, digest: "latest@sha256:previous", want: apiv1alpha1.Pending, wantWorking: true},
		{name: "stalled on the previous chart keeps Flux's message", ociRevision: currentRevision, conditions: stalledBoom, digest: previousDigest, want: apiv1alpha1.Pending, wantWorking: true, wantMessage: "boom"},
		{name: "stalled before any attempt", ociRevision: currentRevision, conditions: stalledBoom, want: apiv1alpha1.Failed, wantMessage: "boom"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			repo := &sourcev1.OCIRepository{}
			if tt.ociRevision != "" {
				repo.Status.Artifact = &meta.Artifact{Revision: tt.ociRevision}
			}
			hr := &helmv2.HelmRelease{
				Status: helmv2.HelmReleaseStatus{Conditions: tt.conditions, LastAttemptedRevisionDigest: tt.digest},
			}
			status := helmReleaseStatus(resources.NewManagedObject(repo, resources.ManagedObjectContext{}))(hr, apiv1alpha1.PlatformCluster)
			if status.Phase != tt.want {
				t.Fatalf("phase = %q, want %q", status.Phase, tt.want)
			}
			if status.Working != tt.wantWorking {
				t.Fatalf("working = %v, want %v", status.Working, tt.wantWorking)
			}
			if !strings.Contains(status.Message, tt.wantMessage) {
				t.Fatalf("message = %q, want it to contain %q", status.Message, tt.wantMessage)
			}
		})
	}
}

func TestManageFluxResources_HelmReleasesCheckTheOCIRepositoryArtifact(t *testing.T) {
	cluster := &fakeManagedCluster{ns: testTenantNS}
	ManageFluxResources(ManageFluxResourcesParams{
		Cluster:          cluster,
		Obj:              &apiv1alpha1.OtelOperator{ObjectMeta: metav1.ObjectMeta{Name: testMCPName, Namespace: "default"}},
		KubeStackVersion: apiv1alpha1.KubeStackVersion{Version: "v0.20.1"},
	})
	if len(cluster.objects) != 3 {
		t.Fatalf("expected 3 objects, got %d", len(cluster.objects))
	}

	// The OCIRepository has the new chart; both HelmReleases are still ready for the previous one.
	repo := cluster.objects[0].GetObject().(*sourcev1.OCIRepository)
	repo.Status.Artifact = &meta.Artifact{Revision: "0.20.1@sha256:current"}
	for _, mo := range cluster.objects[1:] {
		hr := mo.GetObject().(*helmv2.HelmRelease)
		hr.Status = helmv2.HelmReleaseStatus{
			Conditions:                  []metav1.Condition{{Type: meta.ReadyCondition, Status: metav1.ConditionTrue}},
			LastAttemptedRevisionDigest: "sha256:previous",
		}
		if got := mo.GetStatus(apiv1alpha1.PlatformCluster).Phase; got != apiv1alpha1.Pending {
			t.Errorf("%s phase = %q, want %q", hr.Name, got, apiv1alpha1.Pending)
		}
	}
}

func TestArtifactDigest(t *testing.T) {
	for revision, want := range map[string]string{
		"0.1.0@sha256:abc": "sha256:abc",
		"sha256:abc":       "sha256:abc",
	} {
		if got := artifactDigest(revision); got != want {
			t.Fatalf("artifactDigest(%q) = %q, want %q", revision, got, want)
		}
	}
}

func TestAttemptedArtifact(t *testing.T) {
	tests := []struct {
		revision, lastAttempted string
		want                    bool
	}{
		{revision: "3.0.0@sha256:a", lastAttempted: "sha256:a", want: true},
		{revision: "latest@sha256:a", lastAttempted: "latest@sha256:a", want: true},
		{revision: "sha256:a", lastAttempted: "sha256:a", want: true},
		{revision: "latest@sha256:a", lastAttempted: "sha256:b", want: false},
		{revision: "3.0.0@sha256:a", lastAttempted: "sha256:b", want: false},
	}
	for _, tt := range tests {
		if got := attemptedArtifact(tt.lastAttempted, tt.revision); got != tt.want {
			t.Errorf("attemptedArtifact(%q, %q) = %v, want %v", tt.lastAttempted, tt.revision, got, tt.want)
		}
	}
}

func TestManageFluxResources_NoChartPullSecret(t *testing.T) {
	cluster := &fakeManagedCluster{ns: testTenantNS}
	obj := &apiv1alpha1.OtelOperator{
		ObjectMeta: metav1.ObjectMeta{Name: "test"},
		Spec:       apiv1alpha1.OtelOperatorSpec{Version: "v0.1.0"},
	}

	ManageFluxResources(ManageFluxResourcesParams{
		Cluster:            cluster,
		CPNamespace:        "ns",
		WorkloadNamespace:  "ns",
		Obj:                obj,
		KubeStackVersion:   apiv1alpha1.KubeStackVersion{Version: "v0.1.0", ChartURL: &chartURL},
		PollInterval:       time.Minute,
		WorkloadHelmValues: mustWorkloadHelmValues(t),
		CRDHelmValues:      mustCRDHelmValues(t),
		ClusterContext: clusteraccess.ClusterContext{
			MCPAccessSecretKey:      client.ObjectKey{Name: "cp-sec"},
			WorkloadAccessSecretKey: client.ObjectKey{Name: "sec"},
		},
	})

	ociMO := cluster.objects[0]
	if err := ociMO.Reconcile(context.Background()); err != nil {
		t.Fatalf("reconcile error: %v", err)
	}
	ociRepo := ociMO.GetObject().(*sourcev1.OCIRepository)
	if ociRepo.Spec.SecretRef != nil {
		t.Errorf("expected no SecretRef when ChartPullSecretName is empty, got %v", ociRepo.Spec.SecretRef)
	}
}

func mustCRDHelmValues(t *testing.T) *apiextensionsv1.JSON {
	t.Helper()
	values, err := helm.CRDHelmValues(nil)
	if err != nil {
		t.Fatalf("CRDHelmValues failed: %v", err)
	}
	return values
}

func TestManageFluxResources_WorkloadHelmReleaseHasCPAccessPostRenderer(t *testing.T) {
	const saSecret = "kube-api-access-otel-operator-server"
	cluster := &fakeManagedCluster{ns: testTenantNS}
	obj := &apiv1alpha1.OtelOperator{
		ObjectMeta: metav1.ObjectMeta{Name: testMCPName},
		Spec:       apiv1alpha1.OtelOperatorSpec{Version: "v0.20.0"},
	}

	ManageFluxResources(ManageFluxResourcesParams{
		Cluster:            cluster,
		CPNamespace:        "ns",
		WorkloadNamespace:  "ns",
		Obj:                obj,
		KubeStackVersion:   apiv1alpha1.KubeStackVersion{Version: "v0.20.0"},
		PollInterval:       time.Minute,
		WorkloadHelmValues: mustWorkloadHelmValues(t),
		CRDHelmValues:      mustCRDHelmValues(t),
		SASecretName:       saSecret,
		ClusterContext: clusteraccess.ClusterContext{
			MCPAccessSecretKey:      client.ObjectKey{Name: "cp-sec"},
			WorkloadAccessSecretKey: client.ObjectKey{Name: "sec"},
		},
	})

	workloadHRMO := cluster.objects[2]
	if err := workloadHRMO.Reconcile(context.Background()); err != nil {
		t.Fatalf("reconcile error: %v", err)
	}
	workloadHR := workloadHRMO.GetObject().(*helmv2.HelmRelease)
	if len(workloadHR.Spec.PostRenderers) != 1 {
		t.Fatalf("expected 1 post-renderer, got %d", len(workloadHR.Spec.PostRenderers))
	}
	kz := workloadHR.Spec.PostRenderers[0].Kustomize
	if kz == nil || len(kz.Patches) != 1 {
		t.Fatalf("expected 1 kustomize patch, got %v", kz)
	}
	if kz.Patches[0].Target == nil || kz.Patches[0].Target.Kind != "Deployment" {
		t.Fatalf("expected patch target kind Deployment, got %v", kz.Patches[0].Target)
	}
	if !strings.Contains(kz.Patches[0].Patch, saSecret) {
		t.Errorf("post-renderer patch should reference secret %q, patch: %s", saSecret, kz.Patches[0].Patch)
	}
	// CRD HelmRelease must NOT have post-renderers
	crdHRMO := cluster.objects[1]
	if err := crdHRMO.Reconcile(context.Background()); err != nil {
		t.Fatalf("CRD reconcile error: %v", err)
	}
	crdHR := crdHRMO.GetObject().(*helmv2.HelmRelease)
	if len(crdHR.Spec.PostRenderers) != 0 {
		t.Fatalf("CRD HelmRelease must not have post-renderers, got %d", len(crdHR.Spec.PostRenderers))
	}
}

func mustWorkloadHelmValues(t *testing.T) *apiextensionsv1.JSON {
	t.Helper()
	values, err := helm.WorkloadHelmValues(nil)
	if err != nil {
		t.Fatalf("WorkloadHelmValues failed: %v", err)
	}
	return values
}

func assertKubeStackWorkloadValues(t *testing.T, values *apiextensionsv1.JSON) {
	t.Helper()
	var root map[string]json.RawMessage
	if err := json.Unmarshal(values.Raw, &root); err != nil {
		t.Fatalf("invalid values JSON: %v", err)
	}
	var crds struct {
		InstallOtel       bool `json:"installOtel"`
		InstallPrometheus bool `json:"installPrometheus"`
	}
	if err := json.Unmarshal(root["crds"], &crds); err != nil {
		t.Fatalf("invalid crds JSON: %v", err)
	}
	if crds.InstallOtel || crds.InstallPrometheus {
		t.Fatalf("unexpected kube-stack workload crds values: %#v", crds)
	}
	var op struct {
		Enabled bool `json:"enabled"`
		CRDs    struct {
			Create bool `json:"create"`
		} `json:"crds"`
	}
	if err := json.Unmarshal(root["opentelemetry-operator"], &op); err != nil {
		t.Fatalf("invalid opentelemetry-operator JSON: %v", err)
	}
	if !op.Enabled || op.CRDs.Create {
		t.Fatalf("unexpected opentelemetry-operator workload values: %#v", op)
	}
}

func assertKubeStackCRDValues(t *testing.T, values *apiextensionsv1.JSON) {
	t.Helper()
	var root map[string]json.RawMessage
	if err := json.Unmarshal(values.Raw, &root); err != nil {
		t.Fatalf("invalid values JSON: %v", err)
	}
	var op struct {
		Enabled bool `json:"enabled"`
	}
	if err := json.Unmarshal(root["opentelemetry-operator"], &op); err != nil {
		t.Fatalf("invalid opentelemetry-operator JSON: %v", err)
	}
	if op.Enabled {
		t.Fatal("expected opentelemetry-operator.enabled=false")
	}
	var crds struct {
		InstallOtel       bool `json:"installOtel"`
		InstallPrometheus bool `json:"installPrometheus"`
	}
	if err := json.Unmarshal(root["crds"], &crds); err != nil {
		t.Fatalf("invalid crds JSON: %v", err)
	}
	if !crds.InstallOtel || crds.InstallPrometheus {
		t.Fatalf("unexpected kube-stack crds values: %#v", crds)
	}
}

type fakeManagedCluster struct {
	ns      string
	objects []resources.ManagedObject
}

var _ resources.ManagedCluster = &fakeManagedCluster{}

func (f *fakeManagedCluster) AddObject(o resources.ManagedObject)   { f.objects = append(f.objects, o) }
func (f *fakeManagedCluster) GetObjects() []resources.ManagedObject { return f.objects }
func (f *fakeManagedCluster) GetDefaultNamespace() string           { return f.ns }
func (f *fakeManagedCluster) GetHostAndPort() (string, string)      { return "localhost", "6443" }
func (f *fakeManagedCluster) GetConfig() *rest.Config               { return nil }
func (f *fakeManagedCluster) GetClient() client.Client              { return nil }
func (f *fakeManagedCluster) GetCluster() *clusters.Cluster         { return nil }
func (f *fakeManagedCluster) GetClusterType() resources.ClusterType {
	return resources.ClusterTypePlatform
}
