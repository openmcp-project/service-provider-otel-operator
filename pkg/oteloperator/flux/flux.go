package flux

import (
	"context"
	"fmt"
	"strings"
	"time"

	helmv2 "github.com/fluxcd/helm-controller/api/v2"
	"github.com/fluxcd/pkg/apis/kustomize"
	"github.com/fluxcd/pkg/apis/meta"
	"github.com/fluxcd/pkg/runtime/conditions"
	sourcev1 "github.com/fluxcd/source-controller/api/v1"
	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/openmcp-project/opencontrolplane-runtime/pkg/serviceprovider/clusteraccess"

	apiv1alpha1 "github.com/openmcp-project/service-provider-otel-operator/api/v1alpha1"
	"github.com/openmcp-project/service-provider-otel-operator/pkg/oteloperator/resources"
)

// ManageFluxResourcesParams groups all parameters to create the required Flux resources.
type ManageFluxResourcesParams struct {
	Cluster             resources.ManagedCluster
	CPNamespace         string
	WorkloadNamespace   string
	ChartPullSecretName string
	Obj                 *apiv1alpha1.OtelOperator
	KubeStackVersion    apiv1alpha1.KubeStackVersion
	PollInterval        time.Duration
	WorkloadHelmValues  *apiextensionsv1.JSON
	CRDHelmValues       *apiextensionsv1.JSON
	ClusterContext      clusteraccess.ClusterContext
	// SASecretName is the name of the secret on the workload cluster that holds the
	// CP cluster service-account token and CA certificate for the otel-operator.
	SASecretName string
	// CABundleRef, if set, adds a post-renderer patch that mounts the named ConfigMap
	// as a volume into the opentelemetry-operator Deployment and sets SSL_CERT_DIR.
	CABundleRef *corev1.ConfigMapKeySelector
}

const (
	workloadHelmReleaseSuffix = "-workload"
	crdHelmReleaseSuffix      = "-crds"
)

// ManageFluxResources configures one opentelemetry-kube-stack OCIRepository and two HelmReleases:
// CRDs to CP, opentelemetry-operator runtime resources to workload.
func ManageFluxResources(p ManageFluxResourcesParams) {
	kubeStackOCIRepo := newOCIRepository(p)
	p.Cluster.AddObject(kubeStackOCIRepo)

	crdHelmRelease := resources.NewManagedObject(&helmv2.HelmRelease{
		ObjectMeta: metav1.ObjectMeta{
			Name:      helmReleaseName(p.Obj.Name, crdHelmReleaseSuffix),
			Namespace: p.Cluster.GetDefaultNamespace(),
		},
	}, resources.ManagedObjectContext{
		ReconcileFunc: func(_ context.Context, o client.Object) error {
			release, ok := o.(*helmv2.HelmRelease)
			if !ok {
				return fmt.Errorf("expected *helmv2.HelmRelease, got %T", o)
			}
			release.Spec = baseHelmReleaseSpec(p, p.CRDHelmValues, p.CPNamespace, kubeStackOCIRepo.GetObject().GetName())
			release.Spec.KubeConfig = &meta.KubeConfigReference{
				SecretRef: &meta.SecretKeyReference{
					Name: p.ClusterContext.MCPAccessSecretKey.Name,
					Key:  "kubeconfig",
				},
			}
			release.Spec.ReleaseName = helmReleaseName(p.Obj.Name, crdHelmReleaseSuffix)
			release.Spec.Install.CRDs = helmv2.Create
			release.Spec.Upgrade.CRDs = helmv2.CreateReplace
			release.Spec.Uninstall = orphanUninstall()
			return nil
		},
		DependsOn:      []resources.ManagedObject{kubeStackOCIRepo},
		DeletionPolicy: resources.Delete,
		StatusFunc:     helmReleaseStatus(kubeStackOCIRepo),
	})
	p.Cluster.AddObject(crdHelmRelease)

	workloadHelmRelease := resources.NewManagedObject(&helmv2.HelmRelease{
		ObjectMeta: metav1.ObjectMeta{
			Name:      helmReleaseName(p.Obj.Name, workloadHelmReleaseSuffix),
			Namespace: p.Cluster.GetDefaultNamespace(),
		},
	}, resources.ManagedObjectContext{
		ReconcileFunc: func(_ context.Context, o client.Object) error {
			release, ok := o.(*helmv2.HelmRelease)
			if !ok {
				return fmt.Errorf("expected *helmv2.HelmRelease, got %T", o)
			}
			release.Spec = baseHelmReleaseSpec(p, p.WorkloadHelmValues, p.WorkloadNamespace, kubeStackOCIRepo.GetObject().GetName())
			release.Spec.KubeConfig = &meta.KubeConfigReference{
				SecretRef: &meta.SecretKeyReference{
					Name: p.ClusterContext.WorkloadAccessSecretKey.Name,
					Key:  "kubeconfig",
				},
			}
			release.Spec.ReleaseName = helmReleaseName(p.Obj.Name, workloadHelmReleaseSuffix)
			release.Spec.DependsOn = []helmv2.DependencyReference{
				{Name: helmReleaseName(p.Obj.Name, crdHelmReleaseSuffix)},
			}
			var postRenderers []helmv2.PostRenderer
			if p.SASecretName != "" {
				postRenderers = append(postRenderers, cpAccessPostRenderers(p.SASecretName)...)
			}
			if p.CABundleRef != nil {
				postRenderers = append(postRenderers, caVolumePostRenderer(p.CABundleRef)...)
			}
			if len(postRenderers) > 0 {
				release.Spec.PostRenderers = postRenderers
			}
			return nil
		},
		DependsOn:      []resources.ManagedObject{kubeStackOCIRepo, crdHelmRelease},
		DeletionPolicy: resources.Delete,
		StatusFunc:     helmReleaseStatus(kubeStackOCIRepo),
	})
	p.Cluster.AddObject(workloadHelmRelease)
}

func newOCIRepository(p ManageFluxResourcesParams) resources.ManagedObject {
	return resources.NewManagedObject(&sourcev1.OCIRepository{
		ObjectMeta: metav1.ObjectMeta{
			Name:      p.Obj.Name,
			Namespace: p.Cluster.GetDefaultNamespace(),
		},
	}, resources.ManagedObjectContext{
		ReconcileFunc: func(_ context.Context, o client.Object) error {
			repo, ok := o.(*sourcev1.OCIRepository)
			if !ok {
				return fmt.Errorf("expected *sourcev1.OCIRepository, got %T", o)
			}
			if p.KubeStackVersion.ChartURL == nil {
				// this should never happen as long as defaulting works properly
				return fmt.Errorf("missing ChartURL definition for opentelemetry-kube-stack version %s", p.KubeStackVersion.Version)
			}
			repo.Spec = sourcev1.OCIRepositorySpec{
				Interval: &metav1.Duration{Duration: p.PollInterval},
				URL:      *p.KubeStackVersion.ChartURL,
				LayerSelector: &sourcev1.OCILayerSelector{
					MediaType: "application/vnd.cncf.helm.chart.content.v1.tar+gzip",
					Operation: "extract",
				},
			}
			repo.Spec.Reference = &sourcev1.OCIRepositoryRef{Tag: strings.TrimPrefix(p.KubeStackVersion.Version, "v")}
			if p.ChartPullSecretName != "" {
				repo.Spec.SecretRef = &meta.LocalObjectReference{
					Name: p.ChartPullSecretName,
				}
			}
			return nil
		},
		DependsOn:      []resources.ManagedObject{},
		DeletionPolicy: resources.Delete,
		StatusFunc:     Status,
	})
}

func baseHelmReleaseSpec(p ManageFluxResourcesParams, values *apiextensionsv1.JSON, targetNamespace, chartRefName string) helmv2.HelmReleaseSpec {
	return helmv2.HelmReleaseSpec{
		Interval: metav1.Duration{Duration: p.PollInterval},
		ChartRef: &helmv2.CrossNamespaceSourceReference{
			Kind:      "OCIRepository",
			Name:      chartRefName,
			Namespace: p.Cluster.GetDefaultNamespace(),
		},
		Install: &helmv2.Install{
			Remediation: &helmv2.InstallRemediation{
				Retries: 3,
			},
			CreateNamespace:         true,
			DisableSchemaValidation: true,
		},
		Upgrade: &helmv2.Upgrade{
			DisableSchemaValidation: true,
		},
		Values:           values,
		TargetNamespace:  targetNamespace,
		StorageNamespace: targetNamespace,
	}
}

func helmReleaseName(name, suffix string) string {
	return name + suffix
}

func orphanUninstall() *helmv2.Uninstall {
	policy := "orphan"
	return &helmv2.Uninstall{DeletionPropagation: &policy}
}

// Status indicates whether the given Flux object is terminating, pending, failed, or ready, and whether
// Flux is still actively working on the current generation. Flux stamps the generation it reconciled on
// each condition. Until the Ready condition carries the current generation, it belongs to an older spec, so
// the object is pending. An object that Flux has stopped retrying (Stalled=True) is failed. Working is true
// while Flux hasn't reached a verdict on the current generation: no Ready condition, a stale
// observedGeneration, or Ready=Unknown (helm-controller and source-controller set Unknown while they run an
// action). Ready=False for the current generation is a failure, so readinessResult backs off for it.
func Status(o client.Object, rl apiv1alpha1.ResourceLocation) resources.Status {
	fluxObject, ok := o.(conditions.Getter)
	if !ok {
		return resources.Status{
			Phase:    apiv1alpha1.Unknown,
			Message:  fmt.Sprintf("Object %T does not implement conditions.Getter.", o),
			Location: rl,
		}
	}
	if !o.GetDeletionTimestamp().IsZero() {
		return resources.Status{
			Phase:    apiv1alpha1.Terminating,
			Message:  "Resource is terminating",
			Location: rl,
		}
	}
	if ready := conditions.Get(fluxObject, meta.ReadyCondition); ready != nil && ready.ObservedGeneration != o.GetGeneration() {
		return resources.Status{
			Phase:    apiv1alpha1.Pending,
			Working:  true,
			Message:  "Waiting for Flux to reconcile the latest changes",
			Location: rl,
		}
	}
	if conditions.IsReady(fluxObject) {
		return resources.Status{
			Phase:    apiv1alpha1.Ready,
			Message:  fluxStatusMessage(fluxObject, "Resource is ready"),
			Location: rl,
		}
	}
	if conditions.IsStalled(fluxObject) {
		return resources.Status{
			Phase:    apiv1alpha1.Failed,
			Message:  fluxStatusMessage(fluxObject, "Resource is stalled"),
			Location: rl,
		}
	}
	// Ready=False or Unknown for the current generation, not stalled. Only Unknown means Flux is busy.
	// Reconciling=True can't tell busy from failed: Flux keeps it after a failed reconcile until one succeeds.
	return resources.Status{
		Phase:    apiv1alpha1.Pending,
		Working:  conditions.IsUnknown(fluxObject, meta.ReadyCondition),
		Message:  fluxStatusMessage(fluxObject, "Resource is not ready"),
		Location: rl,
	}
}

// helmReleaseStatus returns the StatusFunc for a HelmRelease that installs the chart of ociRepo. The
// chart version is set on the OCIRepository, so a version change doesn't change the HelmRelease's
// generation, and its Ready or Stalled condition can still belong to the previous chart. helm-controller
// records the artifact it last attempted; until that refers to the OCIRepository's current artifact, the
// HelmRelease is pending, and Flux's own Ready message is kept in the status message. Without a current
// artifact there is nothing newer to catch up to, so the HelmRelease's own verdict stands.
func helmReleaseStatus(ociRepo resources.ManagedObject) resources.StatusFunc {
	return func(o client.Object, rl apiv1alpha1.ResourceLocation) resources.Status {
		status := Status(o, rl)
		if status.Phase != apiv1alpha1.Ready && status.Phase != apiv1alpha1.Failed {
			return status
		}
		release, ok := o.(*helmv2.HelmRelease)
		repo, repoOK := ociRepo.GetObject().(*sourcev1.OCIRepository)
		if !ok || !repoOK || repo.Status.Artifact == nil {
			return status
		}
		// An empty digest with Stalled=True is a stall before any attempt (e.g. an invalid CEL expression), which belongs to the current spec.
		if release.Status.LastAttemptedRevisionDigest == "" && conditions.IsStalled(release) {
			return status
		}
		if !attemptedArtifact(release.Status.LastAttemptedRevisionDigest, repo.Status.Artifact.Revision) {
			// The verdict belongs to an older chart; Flux still has to apply the current one, so it is working.
			return resources.Status{
				Phase:    apiv1alpha1.Pending,
				Working:  true,
				Message:  waitingForChartMessage(release),
				Location: rl,
			}
		}
		return status
	}
}

// waitingForChartMessage returns the pending message for a HelmRelease that hasn't attempted the current
// chart yet, with Flux's own Ready message appended when Ready is False.
func waitingForChartMessage(release *helmv2.HelmRelease) string {
	message := "Waiting for Flux to apply the current chart"
	if ready := conditions.Get(release, meta.ReadyCondition); ready != nil && ready.Status == metav1.ConditionFalse && ready.Message != "" {
		message += ": " + ready.Message
	}
	return message
}

// attemptedArtifact reports whether a HelmRelease's lastAttemptedRevisionDigest refers to the OCIRepository
// artifact revision. helm-controller records only the digest part of "<tag>@<digest>" for a semver tag and the
// whole revision for any other tag (mutateChartWithSourceRevision).
func attemptedArtifact(lastAttemptedRevisionDigest, revision string) bool {
	return lastAttemptedRevisionDigest == revision || lastAttemptedRevisionDigest == artifactDigest(revision)
}

// artifactDigest returns the digest part of an OCIRepository artifact revision, which is either
// "<tag>@<digest>" or "<digest>".
func artifactDigest(revision string) string {
	if _, digest, found := strings.Cut(revision, "@"); found {
		return digest
	}
	return revision
}

func fluxStatusMessage(fluxObject conditions.Getter, fallback string) string {
	for _, conditionType := range []string{meta.ReadyCondition, meta.StalledCondition, meta.ReconcilingCondition} {
		if message := conditions.GetMessage(fluxObject, conditionType); message != "" {
			return message
		}
	}
	return fallback
}

// cpAccessPostRenderers returns a Flux HelmRelease post-renderer that patches the
// opentelemetry-operator Deployment to replace the chart-created "access-token"
// projected volume with the CP cluster credential secret.
//
// Background: the opentelemetry-kube-stack chart (and its opentelemetry-operator
// subchart) do not expose extraVolumes / extraVolumeMounts in their values. When
// automountServiceAccountToken is set to false the chart creates an explicit
// projected volume named "access-token" mounted at
// /var/run/secrets/kubernetes.io/serviceaccount. We replace that volume source
// with the secret that holds the CP cluster SA token and CA cert, so that the
// operator connects to the CP cluster API instead of the local workload cluster.
func cpAccessPostRenderers(saSecretName string) []helmv2.PostRenderer {
	// The patch must be a valid strategic-merge patch document (apiVersion+kind+metadata.name).
	// The kustomize resource factory requires a non-empty metadata.name to parse the patch;
	// when Target is also set, kustomize applies the patch to all matched resources regardless
	// of the name in the patch document, so we use a dummy name here.
	// The volume name "access-token" is fixed by the chart when automountServiceAccountToken=false;
	// strategic merge on the volumes list uses "name" as the merge key and replaces the
	// projected source with our secret.
	patch := fmt.Sprintf(`apiVersion: apps/v1
kind: Deployment
metadata:
  name: dummy
spec:
  template:
    spec:
      volumes:
        - name: access-token
          projected: null
          secret:
            secretName: %s
`, saSecretName)
	return []helmv2.PostRenderer{
		{
			Kustomize: &helmv2.Kustomize{
				Patches: []kustomize.Patch{
					{
						Patch: patch,
						Target: &kustomize.Selector{
							Kind: "Deployment",
						},
					},
				},
			},
		},
	}
}

// caVolumePostRenderer returns a Flux HelmRelease post-renderer that patches the
// opentelemetry-operator Deployment to add the custom CA bundle ConfigMap as a volume
// and mount it into the manager container.
//
// Background: the opentelemetry-operator subchart exposes manager.extraEnvs (used to
// set SSL_CERT_DIR) but has no extraVolumes / extraVolumeMounts values. The volume and
// mount must therefore be injected via a strategic-merge-patch post-renderer.
func caVolumePostRenderer(caRef *corev1.ConfigMapKeySelector) []helmv2.PostRenderer {
	patch := fmt.Sprintf(`apiVersion: apps/v1
kind: Deployment
metadata:
  name: dummy
spec:
  template:
    spec:
      volumes:
        - name: custom-ca-bundle
          configMap:
            name: custom-ca-bundle
            items:
              - key: %s
                path: %s
      containers:
        - name: manager
          volumeMounts:
            - name: custom-ca-bundle
              mountPath: /etc/open-control-plane/custom-ca
              readOnly: true
`, caRef.Key, caRef.Key)
	return []helmv2.PostRenderer{
		{
			Kustomize: &helmv2.Kustomize{
				Patches: []kustomize.Patch{
					{
						Patch: patch,
						Target: &kustomize.Selector{
							Kind: "Deployment",
						},
					},
				},
			},
		},
	}
}
