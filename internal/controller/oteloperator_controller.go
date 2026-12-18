/*
Copyright 2025.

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
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8stypes "k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/openmcp-project/controller-utils/pkg/clusters"
	ctrlerrors "github.com/openmcp-project/controller-utils/pkg/errors"
	"github.com/openmcp-project/extensibility-utils/pkg/tokenrefresh"
	"github.com/openmcp-project/opencontrolplane-runtime/pkg/serviceprovider"
	"github.com/openmcp-project/opencontrolplane-runtime/pkg/serviceprovider/clusteraccess"
	libutils "github.com/openmcp-project/openmcp-operator/lib/utils"

	apiv1alpha1 "github.com/openmcp-project/service-provider-otel-operator/api/v1alpha1"
	"github.com/openmcp-project/service-provider-otel-operator/pkg/oteloperator/authn"
	"github.com/openmcp-project/service-provider-otel-operator/pkg/oteloperator/authz"
	"github.com/openmcp-project/service-provider-otel-operator/pkg/oteloperator/configmap"
	"github.com/openmcp-project/service-provider-otel-operator/pkg/oteloperator/cpresources"
	"github.com/openmcp-project/service-provider-otel-operator/pkg/oteloperator/flux"
	"github.com/openmcp-project/service-provider-otel-operator/pkg/oteloperator/helm"
	"github.com/openmcp-project/service-provider-otel-operator/pkg/oteloperator/instance"
	"github.com/openmcp-project/service-provider-otel-operator/pkg/oteloperator/objectutils"
	"github.com/openmcp-project/service-provider-otel-operator/pkg/oteloperator/resources"
	"github.com/openmcp-project/service-provider-otel-operator/pkg/oteloperator/secret"
)

const (
	namespaceOtelOperator = "opentelemetry-operator-system"

	// progressCheckInterval is how long to wait before checking the managed resources again while Flux is
	// still working on them. Status changes of the managed resources don't trigger a reconcile. The runtime's
	// own requeue is ProviderConfig.PollInterval() today and becomes ~30m with openmcp-project/opencontrolplane-runtime#90.
	progressCheckInterval = 10 * time.Second
	// failedCheckInterval replaces progressCheckInterval once every not-ready managed resource has failed on its
	// current generation without stalling (Ready=False), e.g. a missing chart tag or a pull-secret error. Flux
	// keeps retrying those with backoff but can't fix them by itself, so polling every 10s only adds load.
	// 30s mirrors helm-controller's --requeue-dependency.
	failedCheckInterval = 30 * time.Second
	// ociRepositoryKind is the Kind of a managed OCIRepository in status.resources.
	ociRepositoryKind = "OCIRepository"
)

// OtelOperatorReconciler reconciles an OtelOperator object
type OtelOperatorReconciler struct {
	OnboardingCluster *clusters.Cluster
	PlatformCluster   *clusters.Cluster
	PodNamespace      string
}

// CreateOrUpdate is called on every add or update event
func (r *OtelOperatorReconciler) CreateOrUpdate(ctx context.Context, obj *apiv1alpha1.OtelOperator, pc *apiv1alpha1.ProviderConfig, clusterCtx clusteraccess.ClusterContext) (ctrl.Result, error) {
	serviceprovider.StatusProgressing(obj, "Reconciling", "Reconcile in progress")
	err := r.ensureInstanceID(ctx, obj)
	if err != nil {
		serviceprovider.StatusProgressing(obj, "ReconcileError", err.Error())
		return ctrl.Result{}, err
	}
	mgr, kubeStackVersion, err := r.createObjectManager(obj, pc, clusterCtx, false)
	if err != nil {
		serviceprovider.StatusProgressing(obj, "ReconcileError", err.Error())
		return ctrl.Result{}, ctrlerrors.IgnoreInvalidUserInput(err)
	}
	results, cleanerErr := mgr.Apply(ctx)
	managedResources, resultContainsErrors, working := resultsToResources(ctx, results)
	obj.Status.Resources = managedResources
	if resultContainsErrors || cleanerErr != nil {
		resultWithErrors := errors.New("resources contain reconcile errors")
		if cleanerErr != nil {
			resultWithErrors = fmt.Errorf("resources contain reconcile errors: %w", cleanerErr)
		}
		serviceprovider.StatusProgressing(obj, "ReconcileError", resultWithErrors.Error())
		return ctrl.Result{}, resultWithErrors
	}
	// Only record the version once it has actually been written to the clusters, so a
	// failed upgrade doesn't make deletion assume resources exist under the new version's config.
	obj.Status.InstalledVersion = kubeStackVersion.DeepCopy()
	return readinessResult(obj, managedResources, working), nil
}

// readinessResult sets the status of the OtelOperator from its managed resources and returns when to
// check them again. working reports whether Flux is still busy with any not-ready resource, as opposed to
// all of them having failed on their current generation.
func readinessResult(obj *apiv1alpha1.OtelOperator, resources []apiv1alpha1.ManagedResource, working bool) ctrl.Result {
	switch {
	case allResourcesReady(resources):
		serviceprovider.StatusReady(obj)
		return ctrl.Result{}
	case anyResourceFailed(resources) && !anyOCIRepositoryPending(resources):
		// Flux has stopped retrying, so polling won't change anything. Only a new chart from a pending
		// OCIRepository makes helm-controller retry a stalled HelmRelease; nothing downstream clears a
		// stalled OCIRepository or HelmRelease. A spec change of the OtelOperator triggers a reconcile;
		// otherwise the runtime's default requeue checks again.
		serviceprovider.StatusProgressing(obj, "Stalled", pendingResourcesMessage(resources))
		return ctrl.Result{}
	default:
		serviceprovider.StatusProgressing(obj, "Reconciling", pendingResourcesMessage(resources))
		// Poll quickly only while Flux is busy with the current generation. A resource that failed
		// without stalling waits for a fix or for Flux's next retry, so back off.
		if working {
			return ctrl.Result{RequeueAfter: progressCheckInterval}
		}
		return ctrl.Result{RequeueAfter: failedCheckInterval}
	}
}

// Delete is called on every delete event
func (r *OtelOperatorReconciler) Delete(ctx context.Context, obj *apiv1alpha1.OtelOperator, pc *apiv1alpha1.ProviderConfig, clusterCtx clusteraccess.ClusterContext) (ctrl.Result, error) {
	blockingKinds, err := cpresources.BlockingKinds(ctx, clusterCtx.MCPCluster.Client())
	if err != nil {
		serviceprovider.StatusProgressing(obj, "ReconcileError", err.Error())
		return ctrl.Result{}, err
	}
	if len(blockingKinds) > 0 {
		msg := fmt.Sprintf("waiting for user resources to be deleted: %s", strings.Join(blockingKinds, ", "))
		apimeta.SetStatusCondition(obj.GetConditions(), metav1.Condition{
			Type:               serviceprovider.ServiceProviderConditionReady,
			Status:             metav1.ConditionFalse,
			ObservedGeneration: obj.GetGeneration(),
			Reason:             "UserResourcesExist",
			Message:            msg,
		})
		obj.SetObservedGeneration(obj.GetGeneration())
		obj.SetPhase(serviceprovider.StatusPhaseTerminating)
		return ctrl.Result{RequeueAfter: time.Second * 5}, nil
	}
	serviceprovider.StatusTerminating(obj)
	mgr, _, err := r.createObjectManager(obj, pc, clusterCtx, true)
	if err != nil {
		serviceprovider.StatusProgressing(obj, "ReconcileError", err.Error())
		return ctrl.Result{}, ctrlerrors.IgnoreInvalidUserInput(err)
	}
	results, cleanerErr := mgr.Delete(ctx)
	managedResources, resultContainsErrors, _ := resultsToResources(ctx, results)
	obj.Status.Resources = managedResources
	if resultContainsErrors || cleanerErr != nil {
		resultWithErrors := errors.New("resources contain reconcile errors")
		if cleanerErr != nil {
			resultWithErrors = fmt.Errorf("resources contain reconcile errors: %w", cleanerErr)
		}
		serviceprovider.StatusProgressing(obj, "ReconcileError", resultWithErrors.Error())
		return ctrl.Result{}, resultWithErrors
	}
	if resources.AllDeleted(results) {
		return ctrl.Result{}, nil
	}
	return ctrl.Result{RequeueAfter: time.Second * 5}, nil
}

func (r *OtelOperatorReconciler) createObjectManager(obj *apiv1alpha1.OtelOperator, pc *apiv1alpha1.ProviderConfig, clusterCtx clusteraccess.ClusterContext, forDelete bool) (resources.Manager, apiv1alpha1.KubeStackVersion, error) {
	tenantNamespace, kubeStackVersion, err := r.prepareInputs(obj, pc, forDelete)
	if err != nil {
		return nil, apiv1alpha1.KubeStackVersion{}, err
	}
	helmValues, err := helm.ExtractHelmValues(kubeStackVersion.HelmValues)
	if err != nil {
		return nil, apiv1alpha1.KubeStackVersion{}, fmt.Errorf("failed to extract helm values: %w", err)
	}

	otelOperatorNamespace := operatorNamespace(helmValues)
	workloadNamespace := instance.Namespace(obj)

	platformCluster := resources.NewManagedCluster(r.PlatformCluster, r.PlatformCluster.RESTConfig(), tenantNamespace, resources.ClusterTypePlatform)
	cpCluster := resources.NewManagedCluster(clusterCtx.MCPCluster, clusterCtx.MCPCluster.RESTConfig(), otelOperatorNamespace, resources.ClusterTypeCP)
	workloadCluster := resources.NewManagedCluster(clusterCtx.WorkloadCluster, clusterCtx.WorkloadCluster.RESTConfig(), workloadNamespace, resources.ClusterTypeWorkload)

	mgr := resources.NewManager()
	mgr.AddCluster(cpCluster)
	mgr.AddCluster(workloadCluster)
	mgr.AddCluster(platformCluster)

	// ServiceAccount on CP + token Secret on workload so otel-operator connects to CP API.
	cpServiceAccount := CPServiceAccount(otelOperatorNamespace)
	cpServiceAccount.Configure(workloadCluster, cpCluster)
	authz.Configure(cpCluster, cpServiceAccount)

	workloadHelmValues, crdHelmValues, err := prepareHelmValues(kubeStackVersion.HelmValues, cpCluster, cpServiceAccount.KubeAPIAccess())
	if err != nil {
		return nil, apiv1alpha1.KubeStackVersion{}, fmt.Errorf("failed to prepare helm values: %w", err)
	}

	workloadHelmValues, caConfigMapsToKeep, err := r.applyCABundle(pc, workloadHelmValues, workloadCluster, workloadNamespace)
	if err != nil {
		return nil, apiv1alpha1.KubeStackVersion{}, fmt.Errorf("failed to apply CA bundle: %w", err)
	}

	var chartPullSecret string
	if kubeStackVersion.ChartPullSecret != nil {
		chartPullSecret = *kubeStackVersion.ChartPullSecret
	}
	prefixedChartPullSecret, chartSecretsToKeep, err := r.syncChartPullSecret(platformCluster, chartPullSecret, tenantNamespace)
	if err != nil {
		return nil, apiv1alpha1.KubeStackVersion{}, err
	}

	imagePullSecretsToKeep := r.syncImagePullSecrets(workloadCluster, obj, helmValues)

	mgr.AddCleaner(configmap.NewConfigMapCleaner(workloadCluster, instance.Namespace(obj), caConfigMapsToKeep))
	mgr.AddCleaner(secret.NewSecretCleaner(workloadCluster, instance.Namespace(obj), append(slices.Clone(imagePullSecretsToKeep), corev1.LocalObjectReference{Name: cpServiceAccount.KubeAPIAccess()})))
	mgr.AddCleaner(secret.NewSecretCleaner(platformCluster, tenantNamespace, chartSecretsToKeep))

	flux.ManageFluxResources(flux.ManageFluxResourcesParams{
		Cluster:             platformCluster,
		CPNamespace:         otelOperatorNamespace,
		WorkloadNamespace:   workloadNamespace,
		ChartPullSecretName: prefixedChartPullSecret,
		Obj:                 obj,
		KubeStackVersion:    kubeStackVersion,
		PollInterval:        pc.PollInterval(),
		WorkloadHelmValues:  workloadHelmValues,
		CRDHelmValues:       crdHelmValues,
		ClusterContext:      clusterCtx,
		SASecretName:        cpServiceAccount.KubeAPIAccess(),
		CABundleRef:         pc.Spec.CABundleRef,
	})

	return mgr, kubeStackVersion, nil
}

// operatorNamespace returns the namespace of the otel-operator on the CP cluster.
func operatorNamespace(helmValues *helm.Values) string {
	if helmValues.NamespaceOverride != "" {
		return helmValues.NamespaceOverride
	}
	return namespaceOtelOperator
}

// CPServiceAccount returns the otel-operator ServiceAccount in the given namespace on the CP cluster.
func CPServiceAccount(otelOperatorNamespace string) *authn.ManagedServiceAccount {
	return &authn.ManagedServiceAccount{
		NamespacedName: k8stypes.NamespacedName{
			Name:      "otel-operator-server",
			Namespace: otelOperatorNamespace,
		},
	}
}

// TokenBinding returns the token binding of an OtelOperator for the token refresh controller.
// The ServiceAccount namespace depends on the Helm values of the selected version, so the ProviderConfig
// named providerName is read from the platform cluster.
func (r *OtelOperatorReconciler) TokenBinding(providerName string) tokenrefresh.BindingFunc[*apiv1alpha1.OtelOperator] {
	return func(ctx context.Context, obj *apiv1alpha1.OtelOperator) (tokenrefresh.Binding, bool, error) {
		// the instance namespace is known once the OtelOperator controller has assigned the instance ID
		if instance.GetID(obj) == "" {
			return tokenrefresh.Binding{}, false, nil
		}
		pc := &apiv1alpha1.ProviderConfig{}
		if err := r.PlatformCluster.Client().Get(ctx, k8stypes.NamespacedName{Name: providerName}, pc); err != nil {
			return tokenrefresh.Binding{}, false, fmt.Errorf("failed to get provider config %s: %w", providerName, err)
		}
		kubeStackVersion, err := selectKubeStackVersion(obj.Spec.Version, pc)
		if err != nil {
			return tokenrefresh.Binding{}, false, fmt.Errorf("failed to select opentelemetry-kube-stack version: %w", err)
		}
		helmValues, err := helm.ExtractHelmValues(kubeStackVersion.HelmValues)
		if err != nil {
			return tokenrefresh.Binding{}, false, fmt.Errorf("failed to extract helm values: %w", err)
		}
		return CPServiceAccount(operatorNamespace(helmValues)).TokenBinding(instance.Namespace(obj)), true, nil
	}
}

func (r *OtelOperatorReconciler) prepareInputs(obj *apiv1alpha1.OtelOperator, pc *apiv1alpha1.ProviderConfig, forDelete bool) (string, apiv1alpha1.KubeStackVersion, error) {
	tenantNamespace, err := libutils.StableMCPNamespace(obj.Name, obj.Namespace)
	if err != nil {
		return "", apiv1alpha1.KubeStackVersion{}, fmt.Errorf("failed to determine tenant namespace: %w", err)
	}
	kubeStackVersion, err := selectKubeStackVersion(obj.Spec.Version, pc)
	if err != nil {
		if forDelete && obj.Status.InstalledVersion != nil {
			// The version may have been removed from the ProviderConfig; fall back to the
			// version config that was actually used to build the managed resources.
			return tenantNamespace, *obj.Status.InstalledVersion, nil
		}
		return "", apiv1alpha1.KubeStackVersion{}, fmt.Errorf("failed to select opentelemetry-kube-stack version: %w", err)
	}
	return tenantNamespace, kubeStackVersion, nil
}

func prepareHelmValues(helmValues *apiextensionsv1.JSON, cpCluster resources.ManagedCluster, saSecretName string) (*apiextensionsv1.JSON, *apiextensionsv1.JSON, error) {
	workloadHelmValues, err := helm.WorkloadHelmValues(helmValues)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to set workload helm values: %w", err)
	}
	workloadHelmValues, err = helm.AddAuthToHelmValues(workloadHelmValues, cpCluster, saSecretName)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to inject CP auth into helm values: %w", err)
	}
	crdHelmValues, err := helm.CRDHelmValues(helmValues)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to set CRD helm values: %w", err)
	}
	return workloadHelmValues, crdHelmValues, nil
}

func (r *OtelOperatorReconciler) syncImagePullSecrets(workloadCluster resources.ManagedCluster, obj *apiv1alpha1.OtelOperator, helmValues *helm.Values) []corev1.LocalObjectReference {
	secret.ManageSecrets(workloadCluster, helmValues.ImagePullSecrets, secret.CopyConfig{
		SourceClient:    r.PlatformCluster.Client(),
		SourceNamespace: r.PodNamespace,
		TargetNamespace: instance.Namespace(obj),
	})
	return helmValues.ImagePullSecrets
}

func (r *OtelOperatorReconciler) syncChartPullSecret(platformCluster resources.ManagedCluster, chartPullSecret, tenantNamespace string) (string, []corev1.LocalObjectReference, error) {
	if chartPullSecret == "" {
		return "", nil, nil
	}
	prefixedName, err := secret.PrefixSecretName(chartPullSecret)
	if err != nil {
		return "", nil, fmt.Errorf("error generating secret name: %w", err)
	}
	secret.ManageSecrets(platformCluster, []corev1.LocalObjectReference{
		{Name: chartPullSecret},
	}, secret.CopyConfig{
		SourceClient:    r.PlatformCluster.Client(),
		SourceNamespace: r.PodNamespace,
		TargetNamespace: tenantNamespace,
		TargetName:      prefixedName,
	})
	return prefixedName, []corev1.LocalObjectReference{{Name: prefixedName}}, nil
}

// applyCABundle copies the CA bundle ConfigMap from the provider pod namespace to the
// workload cluster instance namespace and injects the matching volume/mount/env into
// workloadHelmValues. Returns the (possibly updated) helm values and the list of
// ConfigMap names that must be kept (for orphan cleanup).
func (r *OtelOperatorReconciler) applyCABundle(pc *apiv1alpha1.ProviderConfig, workloadHelmValues *apiextensionsv1.JSON, workloadCluster resources.ManagedCluster, workloadNamespace string) (*apiextensionsv1.JSON, []corev1.LocalObjectReference, error) {
	if pc.Spec.CABundleRef == nil {
		return workloadHelmValues, nil, nil
	}
	var err error
	workloadHelmValues, err = helm.AddCAHelmValues(workloadHelmValues, pc.Spec.CABundleRef)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to add CA volume to helm values: %w", err)
	}
	configmap.ManageCaConfigMap(workloadCluster, pc.Spec.CABundleRef.LocalObjectReference, configmap.CopyConfig{
		SourceClient:    r.PlatformCluster.Client(),
		SourceNamespace: r.PodNamespace,
		TargetNamespace: workloadNamespace,
		TargetName:      helm.CustomCABundleConfigMapName,
	})
	return workloadHelmValues, []corev1.LocalObjectReference{{Name: helm.CustomCABundleConfigMapName}}, nil
}

func selectKubeStackVersion(requestedVersion string, pc *apiv1alpha1.ProviderConfig) (apiv1alpha1.KubeStackVersion, error) {
	for _, v := range pc.Spec.Versions {
		if v.Version == requestedVersion {
			return v, nil
		}
	}
	return apiv1alpha1.KubeStackVersion{}, fmt.Errorf("%w: requested opentelemetry-kube-stack version (%s) is not available", ctrlerrors.ErrInvalidUserInput, requestedVersion)
}

// resultsToResources converts reconcile results into the status.resources list, and reports whether any
// result carried a reconcile error and whether Flux is still busy with any resource. working is the OR of
// Status.Working across all resources; ready, stalled and terminating resources report false.
func resultsToResources(ctx context.Context, results []resources.Result) ([]apiv1alpha1.ManagedResource, bool, bool) {
	l := log.FromContext(ctx)
	containsError := false
	working := false
	resources := make([]apiv1alpha1.ManagedResource, 0, len(results))
	for _, res := range results {
		obj := res.Object.GetObject()
		status := res.Object.GetStatus(apiv1alpha1.ResourceLocation(res.Cluster.GetClusterType()))
		resources = append(resources, apiv1alpha1.ManagedResource{
			TypedObjectReference: corev1.TypedObjectReference{
				Kind:      reflect.TypeOf(obj).Elem().Name(),
				Name:      obj.GetName(),
				Namespace: nilIfEmptyString(obj.GetNamespace()),
			},
			Phase:    status.Phase,
			Message:  status.Message,
			Location: status.Location,
		})
		if status.Working {
			working = true
		}
		if res.Error != nil {
			containsError = true
			l.Error(res.Error, "objectID", objectutils.ObjectID(obj))
		}
	}
	return resources, containsError, working
}

func nilIfEmptyString(str string) *string {
	if str == "" {
		return nil
	}
	return &str
}

func allResourcesReady(resources []apiv1alpha1.ManagedResource) bool {
	for _, res := range resources {
		if res.Phase != apiv1alpha1.Ready {
			return false
		}
	}
	return true
}

func anyResourceFailed(resources []apiv1alpha1.ManagedResource) bool {
	for _, res := range resources {
		if res.Phase == apiv1alpha1.Failed {
			return true
		}
	}
	return false
}

// anyOCIRepositoryPending reports whether an OCIRepository is neither ready nor failed, i.e. may still
// publish a new artifact.
func anyOCIRepositoryPending(resources []apiv1alpha1.ManagedResource) bool {
	for _, res := range resources {
		if res.Kind == ociRepositoryKind && res.Phase != apiv1alpha1.Ready && res.Phase != apiv1alpha1.Failed {
			return true
		}
	}
	return false
}

func pendingResourcesMessage(resources []apiv1alpha1.ManagedResource) string {
	for _, res := range resources {
		if res.Phase == apiv1alpha1.Ready {
			continue
		}
		message := res.Message
		if message == "" {
			message = "Resource is not ready"
		}
		return fmt.Sprintf("%s %s/%s is %s: %s", res.Kind, ptr.Deref(res.Namespace, ""), res.Name, res.Phase, message)
	}
	return "Reconcile in progress"
}

func (r *OtelOperatorReconciler) ensureInstanceID(ctx context.Context, obj *apiv1alpha1.OtelOperator) error {
	generated := instance.GenerateID(obj)
	if instance.GetID(obj) != generated {
		instance.SetID(obj, generated)
		if err := r.OnboardingCluster.Client().Update(ctx, obj); err != nil {
			return fmt.Errorf("failed to set instance id of otel operator resource %s/%s: %w", obj.Namespace, obj.Name, err)
		}
	}
	return nil
}
