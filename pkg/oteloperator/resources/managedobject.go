package resources

import (
	"context"

	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/openmcp-project/service-provider-otel-operator/api/v1alpha1"
)

// DeletionPolicy distinguishes between normal deletion and orphaning an object.
type DeletionPolicy string

// Deletion policy constants.
const (
	Orphan DeletionPolicy = "orphan"
	Delete DeletionPolicy = "delete"
)

// ReconcileFunc reconciles the given client.Object.
type ReconcileFunc func(ctx context.Context, o client.Object) error

// StatusFunc provides Status information for the given client.Object.
type StatusFunc func(o client.Object, rl v1alpha1.ResourceLocation) Status

// SimpleStatus indicates whether the given object is in phase terminating, pending or ready.
func SimpleStatus(o client.Object, rl v1alpha1.ResourceLocation) Status {
	if !o.GetDeletionTimestamp().IsZero() {
		return Status{
			Phase:    v1alpha1.Terminating,
			Message:  "Resource is terminating.",
			Location: rl,
		}
	}
	if o.GetUID() == "" {
		return Status{
			Phase:    v1alpha1.Pending,
			Message:  "Resource has not been created yet.",
			Location: rl,
		}
	}
	return Status{
		Phase:    v1alpha1.Ready,
		Message:  "Resource exists.",
		Location: rl,
	}
}

// Status defines the status attributes of a ManagedObject.
type Status struct {
	Phase v1alpha1.InstancePhase
	// Working reports whether Flux is still busy with this object's current generation, as opposed to
	// having failed on it without stalling. readinessResult polls quickly while any not-ready resource
	// is working and backs off otherwise.
	Working  bool
	Message  string
	Location v1alpha1.ResourceLocation
}

// NewManagedObject creates a new ManagedObject instance to manage the given client.Object.
func NewManagedObject(o client.Object, moc ManagedObjectContext) ManagedObject {
	if moc.DeletionPolicy == "" {
		moc.DeletionPolicy = Delete
	}
	return &managedObject{
		object:         o,
		reconcileFunc:  moc.ReconcileFunc,
		dependencies:   moc.DependsOn,
		deletionPolicy: moc.DeletionPolicy,
		statusFunc:     moc.StatusFunc,
	}
}

// ManagedObjectContext holds the data to manage a client.Object.
type ManagedObjectContext struct {
	ReconcileFunc  ReconcileFunc
	DependsOn      []ManagedObject
	DeletionPolicy DeletionPolicy
	StatusFunc     StatusFunc
}

// ManagedObject represents an object managed by a Manager.
type ManagedObject interface {
	GetObject() client.Object
	Reconcile(ctx context.Context) error
	GetDependencies() []ManagedObject
	GetDeletionPolicy() DeletionPolicy
	GetStatus(v1alpha1.ResourceLocation) Status
}

var _ ManagedObject = &managedObject{}

type managedObject struct {
	object         client.Object
	reconcileFunc  ReconcileFunc
	statusFunc     StatusFunc
	dependencies   []ManagedObject
	deletionPolicy DeletionPolicy
}

func (m *managedObject) GetStatus(rl v1alpha1.ResourceLocation) Status {
	if m.statusFunc != nil {
		return m.statusFunc(m.object, rl)
	}
	return Status{
		Phase:    v1alpha1.Unknown,
		Message:  "No status function defined.",
		Location: rl,
	}
}

func (m *managedObject) GetDeletionPolicy() DeletionPolicy {
	return m.deletionPolicy
}

func (m *managedObject) GetDependencies() []ManagedObject {
	return m.dependencies
}

func (m *managedObject) Reconcile(ctx context.Context) error {
	if m.reconcileFunc != nil {
		return m.reconcileFunc(ctx, m.object)
	}
	return nil
}

func (m *managedObject) GetObject() client.Object {
	return m.object
}
